// Package logging 把桌面（托盘）形态的 InstrumentHub 日志落到文件。
//
// 为什么需要它：`-H windowsgui` 的构建没有控制台，fmt.Print / log.Print 写的是
// 无效句柄——出错时一行痕迹都不留，现场只能靠"它闪了一下"。所以桌面形态一律
// 把**进程的** stdout/stderr 接到一个管道上，由后台协程按行打时间戳后写入
// `<dir>/hub-YYYYMMDD.log`（追加、按天滚动、保留最近 N 天），有控制台时同时
// 回显（`io.MultiWriter`）。
//
// 使用方式（见 cmd/instrument-hub/main.go）：
//
//	lg, err := logging.Open(dir, logging.Options{Echo: os.Stderr}) // Echo 可为 nil
//	defer lg.Close()
//	lg.Attach()   // 之后所有写 os.Stdout / os.Stderr / log 的输出都进日志
//
// `--headless` 不碰这里：它本来就有控制台，日志照旧直接输出。
package logging

import (
	"bytes"
	"errors"
	"fmt"
	"io"
	"log"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"
)

const (
	// KeepDays 是默认保留天数（启动时清理更早的文件）。
	KeepDays = 14
	// filePrefix / dateLayout 决定文件名形态：hub-20261201.log。
	filePrefix = "hub-"
	dateLayout = "20060102"
	// stampLayout 是每行前面的时间戳格式（本地时间）。
	stampLayout = "2006-01-02 15:04:05"
	// maxPartialLine 限制"迟迟不换行"的输出的缓冲上限，避免无界增长。
	maxPartialLine = 64 << 10
)

// Options 控制日志落盘行为。
type Options struct {
	// Echo 非 nil 时日志同时写给它（有控制台时传 os.Stderr）。
	Echo io.Writer
	// KeepDays 是保留天数，<=0 用默认 14 天。
	KeepDays int
}

// Logger 持有日志文件与进程标准流的接线。
type Logger struct {
	mu    sync.Mutex
	files *rotatingFile
	stamp *lineStamper

	pipeR *os.File
	pipeW *os.File
	done  chan struct{}

	origStdout *os.File
	origStderr *os.File

	closeOnce sync.Once
	closeErr  error
}

// Open 准备日志目录与今天的日志文件，并清理过期文件。
// 此时还没有接管标准流——要接管必须再调 Attach。
func Open(dir string, opts Options) (*Logger, error) {
	if strings.TrimSpace(dir) == "" {
		return nil, errors.New("log dir is empty")
	}
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return nil, fmt.Errorf("create log dir: %w", err)
	}
	keep := opts.KeepDays
	if keep <= 0 {
		keep = KeepDays
	}
	rf := &rotatingFile{dir: dir, keep: keep}
	if err := rf.ensure(time.Now()); err != nil {
		return nil, err
	}
	rf.prune(time.Now())

	var out io.Writer = rf
	if opts.Echo != nil {
		out = io.MultiWriter(rf, opts.Echo)
	}
	return &Logger{files: rf, stamp: newLineStamper(out)}, nil
}

// Path 是当前（今天）日志文件的绝对路径，用于启动时打一行"日志在哪儿"。
func (l *Logger) Path() string { return l.files.Path() }

// Attach 把进程的 stdout/stderr（以及标准库 log 的默认输出）接到日志上。
//
// 做法是经典的 tee：建一个管道，把 os.Stdout/os.Stderr 变量与进程标准句柄都
// 指到写端，后台协程从读端按行取出后写入文件（有控制台时同时回显）。
// 这样 Go 代码、标准库 log、C 运行时/子进程的写入都能被捕获。
func (l *Logger) Attach() error {
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.pipeW != nil {
		return nil // 已经接过
	}
	r, w, err := os.Pipe()
	if err != nil {
		return fmt.Errorf("create log pipe: %w", err)
	}
	l.pipeR, l.pipeW = r, w
	l.done = make(chan struct{})
	go l.pump(r)

	l.origStdout, l.origStderr = os.Stdout, os.Stderr
	os.Stdout, os.Stderr = w, w
	// 默认 logger 在包初始化时就抓了当时的 os.Stderr；必须显式改指。
	// 时间戳由 lineStamper 统一加，这里关掉 log 自己的前缀避免重复。
	log.SetOutput(w)
	log.SetFlags(0)
	setStdHandles(w)
	return nil
}

// pump 把管道里的字节按行交给 lineStamper（Write 是行缓冲的）。
func (l *Logger) pump(r *os.File) {
	defer close(l.done)
	buf := make([]byte, 32<<10)
	for {
		n, err := r.Read(buf)
		if n > 0 {
			_, _ = l.stamp.Write(buf[:n])
		}
		if err != nil {
			return
		}
	}
}

// Close 收尾：断开管道、排空缓冲、落盘。可重复调用。
//
// 写失败一律不算致命（控制台可能已消失），只把第一个错误返回给调用方。
func (l *Logger) Close() error {
	l.closeOnce.Do(func() {
		l.mu.Lock()
		w, r, done := l.pipeW, l.pipeR, l.done
		origOut, origErr := l.origStdout, l.origStderr
		l.pipeW, l.pipeR = nil, nil
		l.mu.Unlock()

		if w != nil {
			_ = w.Close() // 读端随后拿到 EOF
		}
		if r != nil && done != nil {
			select {
			case <-done:
			case <-time.After(2 * time.Second):
			}
			_ = r.Close()
		}
		if origOut != nil {
			os.Stdout = origOut
		}
		if origErr != nil {
			os.Stderr = origErr
			log.SetOutput(origErr)
		}
		l.stamp.Flush()
		if err := l.files.Close(); err != nil {
			l.closeErr = err
		}
	})
	return l.closeErr
}

/* ---------------- 按天滚动的文件 ---------------- */

type rotatingFile struct {
	dir  string
	keep int

	mu   sync.Mutex
	day  string
	f    *os.File
	path string
}

// Write 保证"今天"的文件是打开的——跨过午夜时会自动换文件并清理过期文件。
func (r *rotatingFile) Write(p []byte) (int, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	now := time.Now()
	if err := r.ensureLocked(now); err != nil {
		return 0, err
	}
	return r.f.Write(p)
}

func (r *rotatingFile) Path() string {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.path != "" {
		return r.path
	}
	return filepath.Join(r.dir, filePrefix+time.Now().Format(dateLayout)+".log")
}

func (r *rotatingFile) ensure(now time.Time) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.ensureLocked(now)
}

func (r *rotatingFile) ensureLocked(now time.Time) error {
	day := now.Format(dateLayout)
	if r.f != nil && r.day == day {
		return nil
	}
	if r.f != nil {
		_ = r.f.Close()
		r.f, r.day = nil, ""
	}
	path := filepath.Join(r.dir, filePrefix+day+".log")
	f, err := os.OpenFile(path, os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0o644)
	if err != nil {
		return fmt.Errorf("open log file: %w", err)
	}
	r.f, r.day, r.path = f, day, path
	r.pruneLocked(now)
	return nil
}

func (r *rotatingFile) Close() error {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.f == nil {
		return nil
	}
	err := r.f.Close()
	r.f, r.day = nil, ""
	return err
}

// prune 删除超过保留期的日志文件。删除失败只忽略（可能被别的进程占用）。
func (r *rotatingFile) prune(now time.Time) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.pruneLocked(now)
}

func (r *rotatingFile) pruneLocked(now time.Time) {
	entries, err := os.ReadDir(r.dir)
	if err != nil {
		return
	}
	names := make([]string, 0, len(entries))
	for _, e := range entries {
		if e.IsDir() || !strings.HasPrefix(e.Name(), filePrefix) || !strings.HasSuffix(e.Name(), ".log") {
			continue
		}
		names = append(names, e.Name())
	}
	sort.Strings(names) // 文件名里的日期定长，字典序即时间序
	for _, name := range names {
		day, ok := parseLogDay(name)
		if !ok {
			continue
		}
		if now.Sub(day) > time.Duration(r.keep)*24*time.Hour {
			_ = os.Remove(filepath.Join(r.dir, name))
		}
	}
}

/* ---------------- 逐行加时间戳 ---------------- */

type lineStamper struct {
	mu  sync.Mutex
	out io.Writer
	buf []byte
	now func() time.Time
}

func newLineStamper(out io.Writer) *lineStamper {
	return &lineStamper{out: out, now: time.Now}
}

func (s *lineStamper) Write(p []byte) (int, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	n := len(p)
	s.buf = append(s.buf, p...)
	var firstErr error
	for {
		i := bytes.IndexByte(s.buf, '\n')
		if i < 0 {
			break
		}
		if err := s.emit(s.buf[:i]); err != nil && firstErr == nil {
			firstErr = err
		}
		s.buf = s.buf[i+1:]
	}
	// 不换行的输出（进度条之类）攒到上限就先落一行，防止内存无界增长。
	if len(s.buf) >= maxPartialLine {
		if err := s.emit(s.buf); err != nil && firstErr == nil {
			firstErr = err
		}
		s.buf = s.buf[:0]
	}
	return n, firstErr
}

// Flush 把没有换行结尾的残留内容也写出去（进程退出时用）。
func (s *lineStamper) Flush() {
	s.mu.Lock()
	defer s.mu.Unlock()
	if len(s.buf) == 0 {
		return
	}
	_ = s.emit(s.buf)
	s.buf = s.buf[:0]
}

func (s *lineStamper) emit(line []byte) error {
	line = bytes.TrimRight(line, "\r")
	var err error
	if len(bytes.TrimSpace(line)) == 0 {
		_, err = fmt.Fprintln(s.out)
		return err
	}
	_, err = fmt.Fprintf(s.out, "%s %s\n", s.now().Format(stampLayout), line)
	return err
}

// parseLogDay 暴露给测试：从文件名解析日期。
func parseLogDay(name string) (time.Time, bool) {
	if !strings.HasPrefix(name, filePrefix) || !strings.HasSuffix(name, ".log") {
		return time.Time{}, false
	}
	raw := strings.TrimSuffix(strings.TrimPrefix(name, filePrefix), ".log")
	if _, err := strconv.Atoi(raw); err != nil {
		return time.Time{}, false
	}
	t, err := time.ParseInLocation(dateLayout, raw, time.Local)
	if err != nil {
		return time.Time{}, false
	}
	return t, true
}
