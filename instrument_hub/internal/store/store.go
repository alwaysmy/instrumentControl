package store

import (
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"path/filepath"
	"sync"
	"time"

	"github.com/google/uuid"
	_ "modernc.org/sqlite"

	"github.com/alwaysmy/instrumentHub/internal/model"
)

type Store struct {
	db     *sql.DB
	mu     sync.RWMutex
	bootID string
	path   string
}

type StateChange struct {
	Instrument string
	Fields     map[string]model.FieldState
	Event      model.Event
	Audit      map[string]any
}

type RequestRecord struct {
	RequestID   string         `json:"request_id"`
	Actor       string         `json:"actor"`
	PayloadHash string         `json:"payload_hash"`
	State       string         `json:"state"`
	Result      map[string]any `json:"result,omitempty"`
	CreatedAt   time.Time      `json:"created_at"`
}

func Open(path string) (*Store, error) {
	if err := osMkdirAll(filepath.Dir(path)); err != nil {
		return nil, err
	}
	db, err := sql.Open("sqlite", path)
	if err != nil {
		return nil, err
	}
	db.SetMaxOpenConns(1)
	if _, err := db.Exec(`PRAGMA journal_mode=WAL; PRAGMA synchronous=FULL; PRAGMA foreign_keys=ON;`); err != nil {
		db.Close()
		return nil, err
	}
	s := &Store{db: db, bootID: uuid.NewString(), path: path}
	if err := s.migrate(); err != nil {
		db.Close()
		return nil, err
	}
	return s, nil
}

// BindIdentity 把这份数据库与一个 hub 身份（通常取监听地址）绑定。
//
// 这是 R1 的**第二道闸**：data_dir 解析错（相对路径被进程 CWD 解析）会让
// 多个 hub 打开同一个库，后果是 requests 表互相污染——A 转发的写请求在对端
// 撞上 A 自己写入的 request_id，报 "request_id conflict"，而且两边事件日志
// 完全一样。修 data_dir 是根治；这里再加一道"库已经有主了"的显式拒绝，
// 让同类配置错误在**启动时**就响亮失败，而不是运行期变成极难排查的 409。
func (s *Store) BindIdentity(identity string) error {
	if identity == "" {
		return nil
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	var owner string
	err := s.db.QueryRow(`SELECT value FROM meta WHERE key='hub_identity'`).Scan(&owner)
	switch {
	case err == sql.ErrNoRows:
		_, err = s.db.Exec(`INSERT INTO meta(key, value) VALUES('hub_identity', ?)`, identity)
		return err
	case err != nil:
		return err
	}
	if owner != identity {
		return fmt.Errorf("state database %s already belongs to hub %q (this process is %q): "+
			"two hubs must not share one data_dir — check that data_dir is absolute and unique per hub",
			s.path, owner, identity)
	}
	return nil
}

func (s *Store) Close() error { return s.db.Close() }

// DBForTest 暴露底层 *sql.DB 给测试做"库里的真实行数"类断言。
// 生产代码不要用它——它绕过了 Store 的锁与不变量。
func (s *Store) DBForTest() *sql.DB { return s.db }
func (s *Store) BootID() string     { return s.bootID }
func (s *Store) Path() string       { return s.path }

func (s *Store) migrate() error {
	_, err := s.db.Exec(`
CREATE TABLE IF NOT EXISTS meta (
  key TEXT PRIMARY KEY,
  value TEXT NOT NULL
);
CREATE TABLE IF NOT EXISTS state (
  instrument TEXT NOT NULL,
  field TEXT NOT NULL,
  value_json TEXT NOT NULL,
  quality TEXT NOT NULL,
  source TEXT NOT NULL,
  observed_at TEXT NOT NULL,
  committed_at TEXT NOT NULL,
  field_revision INTEGER NOT NULL,
  connection_generation TEXT NOT NULL,
  PRIMARY KEY (instrument, field)
);
CREATE TABLE IF NOT EXISTS events (
  seq INTEGER PRIMARY KEY AUTOINCREMENT,
  event_id TEXT NOT NULL UNIQUE,
  boot_id TEXT NOT NULL,
  type TEXT NOT NULL,
  instrument TEXT NOT NULL DEFAULT '',
  source TEXT NOT NULL,
  payload_json TEXT NOT NULL DEFAULT '{}',
  created_at TEXT NOT NULL
);
CREATE INDEX IF NOT EXISTS events_seq ON events(seq);
CREATE TABLE IF NOT EXISTS ui_cards (
  instrument TEXT PRIMARY KEY,
  preferred_size TEXT NOT NULL DEFAULT 'medium',
  sort_order INTEGER NOT NULL DEFAULT 0,
  hidden INTEGER NOT NULL DEFAULT 0,
  updated_at TEXT NOT NULL
);
CREATE TABLE IF NOT EXISTS audit (
  seq INTEGER PRIMARY KEY AUTOINCREMENT,
  request_id TEXT NOT NULL DEFAULT '',
  actor TEXT NOT NULL DEFAULT '',
  instrument TEXT NOT NULL DEFAULT '',
  operation TEXT NOT NULL DEFAULT '',
  payload_json TEXT NOT NULL DEFAULT '{}',
  result_json TEXT NOT NULL DEFAULT '{}',
  created_at TEXT NOT NULL
);
CREATE TABLE IF NOT EXISTS requests (
  request_id TEXT PRIMARY KEY,
  actor TEXT NOT NULL DEFAULT '',
  payload_hash TEXT NOT NULL,
  state TEXT NOT NULL,
  result_json TEXT NOT NULL DEFAULT '{}',
  created_at TEXT NOT NULL
);
`)
	if err != nil {
		return err
	}
	return s.ensureRequestActorColumn()
}

func (s *Store) ensureRequestActorColumn() error {
	rows, err := s.db.Query(`PRAGMA table_info(requests)`)
	if err != nil {
		return err
	}
	hasActor := false
	for rows.Next() {
		var cid, notNull, pk int
		var name, columnType string
		var defaultValue any
		if err := rows.Scan(&cid, &name, &columnType, &notNull, &defaultValue, &pk); err != nil {
			rows.Close()
			return err
		}
		if name == "actor" {
			hasActor = true
		}
	}
	if err := rows.Close(); err != nil {
		return err
	}
	if !hasActor {
		_, err := s.db.Exec(`ALTER TABLE requests ADD COLUMN actor TEXT NOT NULL DEFAULT ''`)
		return err
	}
	return nil
}

func (s *Store) LoadState(ctx context.Context) (map[string]map[string]model.FieldState, error) {
	s.mu.RLock()
	defer s.mu.RUnlock()
	rows, err := s.db.QueryContext(ctx, `SELECT instrument, field, value_json, quality, source, observed_at, committed_at, field_revision, connection_generation FROM state`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := make(map[string]map[string]model.FieldState)
	for rows.Next() {
		var inst, field, valueJSON, quality, source, observedAt, committedAt, generation string
		var revision int64
		if err := rows.Scan(&inst, &field, &valueJSON, &quality, &source, &observedAt, &committedAt, &revision, &generation); err != nil {
			return nil, err
		}
		var value any
		if err := json.Unmarshal([]byte(valueJSON), &value); err != nil {
			return nil, err
		}
		observed, _ := time.Parse(time.RFC3339Nano, observedAt)
		committed, _ := time.Parse(time.RFC3339Nano, committedAt)
		if out[inst] == nil {
			out[inst] = make(map[string]model.FieldState)
		}
		out[inst][field] = model.FieldState{
			Value: value, Quality: model.Quality(quality), Source: source,
			ObservedAt: observed, CommittedAt: committed,
			FieldRevision: revision, ConnectionGeneration: generation,
		}
	}
	return out, rows.Err()
}

func (s *Store) Commit(ctx context.Context, change StateChange) (model.Event, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return model.Event{}, err
	}
	defer tx.Rollback()
	now := time.Now().UTC()
	for field, state := range change.Fields {
		valueJSON, err := json.Marshal(state.Value)
		if err != nil {
			return model.Event{}, err
		}
		if state.CommittedAt.IsZero() {
			state.CommittedAt = now
		}
		if state.ObservedAt.IsZero() {
			state.ObservedAt = now
		}
		_, err = tx.ExecContext(ctx, `INSERT INTO state
			(instrument, field, value_json, quality, source, observed_at, committed_at, field_revision, connection_generation)
			VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?)
			ON CONFLICT(instrument, field) DO UPDATE SET
			value_json=excluded.value_json, quality=excluded.quality, source=excluded.source,
			observed_at=excluded.observed_at, committed_at=excluded.committed_at,
			field_revision=excluded.field_revision, connection_generation=excluded.connection_generation`,
			change.Instrument, field, string(valueJSON), string(state.Quality), state.Source,
			state.ObservedAt.Format(time.RFC3339Nano), state.CommittedAt.Format(time.RFC3339Nano),
			state.FieldRevision, state.ConnectionGeneration)
		if err != nil {
			return model.Event{}, err
		}
	}
	if change.Event.EventID == "" {
		change.Event.EventID = uuid.NewString()
	}
	if change.Event.BootID == "" {
		change.Event.BootID = s.bootID
	}
	if change.Event.CreatedAt.IsZero() {
		change.Event.CreatedAt = now
	}
	payloadJSON, _ := json.Marshal(change.Event.Payload)
	res, err := tx.ExecContext(ctx, `INSERT INTO events(event_id, boot_id, type, instrument, source, payload_json, created_at)
		VALUES (?, ?, ?, ?, ?, ?, ?)`, change.Event.EventID, change.Event.BootID, change.Event.Type,
		change.Event.Instrument, change.Event.Source, string(payloadJSON), change.Event.CreatedAt.Format(time.RFC3339Nano))
	if err != nil {
		return model.Event{}, err
	}
	seq, err := res.LastInsertId()
	if err != nil {
		return model.Event{}, err
	}
	change.Event.Seq = seq
	auditJSON, _ := json.Marshal(change.Audit)
	resultJSON, _ := json.Marshal(change.Event.Payload)
	if _, err := tx.ExecContext(ctx, `INSERT INTO audit(request_id, actor, instrument, operation, payload_json, result_json, created_at)
		VALUES (?, ?, ?, ?, ?, ?, ?)`, auditString(change.Audit, "request_id"), auditString(change.Audit, "actor"),
		change.Instrument, auditString(change.Audit, "operation"), string(auditJSON), string(resultJSON), now.Format(time.RFC3339Nano)); err != nil {
		return model.Event{}, err
	}
	if err := tx.Commit(); err != nil {
		return model.Event{}, err
	}
	return change.Event, nil
}

func (s *Store) EventsSince(ctx context.Context, seq int64, limit int) ([]model.Event, error) {
	s.mu.RLock()
	defer s.mu.RUnlock()
	if limit <= 0 || limit > 1000 {
		limit = 500
	}
	rows, err := s.db.QueryContext(ctx, `SELECT seq, event_id, boot_id, type, instrument, source, payload_json, created_at
		FROM events WHERE seq > ? ORDER BY seq LIMIT ?`, seq, limit)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []model.Event
	for rows.Next() {
		var e model.Event
		var payloadJSON, createdAt string
		if err := rows.Scan(&e.Seq, &e.EventID, &e.BootID, &e.Type, &e.Instrument, &e.Source, &payloadJSON, &createdAt); err != nil {
			return nil, err
		}
		_ = json.Unmarshal([]byte(payloadJSON), &e.Payload)
		e.CreatedAt, _ = time.Parse(time.RFC3339Nano, createdAt)
		out = append(out, e)
	}
	return out, rows.Err()
}

// LatestEvents 返回**最新的** n 条事件，按 seq 升序（客户端消费顺序）。
//
// 为什么不能复用 EventsSince(0, n)：那是 `seq > 0 ORDER BY seq LIMIT n`，
// 拿到的是**最老**的 n 条。事件表一旦超过 n 条，回放就永远停在最早那一段，
// 最近的事件一条都到不了客户端（B3：事件页显示的全是月前的波形转储）。
func (s *Store) LatestEvents(ctx context.Context, n int) ([]model.Event, error) {
	s.mu.RLock()
	defer s.mu.RUnlock()
	if n <= 0 || n > 1000 {
		n = 500
	}
	// 先按 seq 降序取 n 条，再在内存里反转成升序——SQLite 的窗口函数在旧版本
	// 上不一定可用，反转一次是零成本且行为明确。
	rows, err := s.db.QueryContext(ctx, `SELECT seq, event_id, boot_id, type, instrument, source, payload_json, created_at
		FROM events ORDER BY seq DESC LIMIT ?`, n)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []model.Event
	for rows.Next() {
		var e model.Event
		var payloadJSON, createdAt string
		if err := rows.Scan(&e.Seq, &e.EventID, &e.BootID, &e.Type, &e.Instrument, &e.Source, &payloadJSON, &createdAt); err != nil {
			return nil, err
		}
		_ = json.Unmarshal([]byte(payloadJSON), &e.Payload)
		e.CreatedAt, _ = time.Parse(time.RFC3339Nano, createdAt)
		out = append(out, e)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	for i, j := 0, len(out)-1; i < j; i, j = i+1, j-1 {
		out[i], out[j] = out[j], out[i]
	}
	return out, nil
}

func (s *Store) LatestSeq(ctx context.Context) (int64, error) {
	s.mu.RLock()
	defer s.mu.RUnlock()
	var seq int64
	err := s.db.QueryRowContext(ctx, `SELECT COALESCE(MAX(seq), 0) FROM events`).Scan(&seq)
	return seq, err
}

func (s *Store) GetRequest(ctx context.Context, requestID string) (RequestRecord, bool, error) {
	s.mu.RLock()
	defer s.mu.RUnlock()
	var r RequestRecord
	var resultJSON, createdAt string
	err := s.db.QueryRowContext(ctx, `SELECT request_id, actor, payload_hash, state, result_json, created_at FROM requests WHERE request_id=?`, requestID).
		Scan(&r.RequestID, &r.Actor, &r.PayloadHash, &r.State, &resultJSON, &createdAt)
	if err == sql.ErrNoRows {
		return RequestRecord{}, false, nil
	}
	if err != nil {
		return RequestRecord{}, false, err
	}
	_ = json.Unmarshal([]byte(resultJSON), &r.Result)
	r.CreatedAt, _ = time.Parse(time.RFC3339Nano, createdAt)
	return r, true, nil
}

func (s *Store) PutRequest(ctx context.Context, r RequestRecord) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	resultJSON, _ := json.Marshal(r.Result)
	_, err := s.db.ExecContext(ctx, `INSERT INTO requests(request_id, actor, payload_hash, state, result_json, created_at)
		VALUES (?, ?, ?, ?, ?, ?) ON CONFLICT(request_id) DO UPDATE SET actor=excluded.actor, payload_hash=excluded.payload_hash,
		state=excluded.state, result_json=excluded.result_json, created_at=excluded.created_at`,
		r.RequestID, r.Actor, r.PayloadHash, r.State, string(resultJSON), r.CreatedAt.Format(time.RFC3339Nano))
	return err
}

func auditString(m map[string]any, key string) string {
	if v, ok := m[key].(string); ok {
		return v
	}
	return ""
}

func osMkdirAll(path string) error {
	if path == "." || path == "" {
		return nil
	}
	return mkdirAll(path)
}

// PrunePolicy 是事件/审计日志的保留策略（B11）。
//
// 两条规则**同时**生效，取更严格的那个：
//   - KeepRows：只保留最新 N 行（防库无限膨胀）；
//   - MaxAgeDays：丢弃早于 D 天的行（防"很久以前的一次调试"永久占着视图）。
type PrunePolicy struct {
	KeepRows   int
	MaxAgeDays int
}

const (
	// MinKeepRows 是保留行数的下限。低于它就把日志清空的风险太高——
	// 配置写错一个 0 不该变成"事件页永远空白"。
	MinKeepRows = 1000
	// MinRetentionDays 是保留天数的下限。
	MinRetentionDays = 1
)

// Validate 拒绝不安全的策略。
func (p PrunePolicy) Validate() error {
	if p.KeepRows < MinKeepRows {
		return fmt.Errorf("event retention keep_rows=%d below minimum %d", p.KeepRows, MinKeepRows)
	}
	if p.MaxAgeDays < 0 {
		return fmt.Errorf("event retention days=%d must not be negative", p.MaxAgeDays)
	}
	if p.MaxAgeDays > 0 && p.MaxAgeDays < MinRetentionDays {
		return fmt.Errorf("event retention days=%d below minimum %d", p.MaxAgeDays, MinRetentionDays)
	}
	return nil
}

// Prune 按策略裁剪 events 与 audit 两张表，返回删掉的行数（按 events 计）。
//
// 两张表必须**同步**裁：events 是 SSE/回放的来源，audit 是事后追责的来源；
// 只裁一张会让"事件里没有、审计里还有"或反之，排障时对不上。
// 这里用 events 的 seq 作为对齐键——两表的 seq 是各自的自增，但同一事务
// 写入的行数严格一致，所以按 seq 范围裁剪可以保持同步。
func (s *Store) Prune(ctx context.Context, policy PrunePolicy) (int64, error) {
	if err := policy.Validate(); err != nil {
		return 0, err
	}
	s.mu.Lock()
	defer s.mu.Unlock()

	// 计算"保留窗口的起点 seq"：第 KeepRows 新的那一行。
	var cutoffSeq int64
	err := s.db.QueryRowContext(ctx, `SELECT COALESCE(MIN(seq), 0) FROM (
		SELECT seq FROM events ORDER BY seq DESC LIMIT ?)`, policy.KeepRows).Scan(&cutoffSeq)
	if err != nil {
		return 0, err
	}

	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return 0, err
	}
	defer func() { _ = tx.Rollback() }()

	var removed int64
	if cutoffSeq > 0 {
		res, err := tx.ExecContext(ctx, `DELETE FROM events WHERE seq < ?`, cutoffSeq)
		if err != nil {
			return 0, err
		}
		removed, _ = res.RowsAffected()
		if _, err := tx.ExecContext(ctx, `DELETE FROM audit WHERE seq < ?`, cutoffSeq); err != nil {
			return 0, err
		}
	}

	// 再按天数裁：两表用同一个时间界，保证同步。
	if policy.MaxAgeDays > 0 {
		cutoff := time.Now().UTC().Add(-time.Duration(policy.MaxAgeDays) * 24 * time.Hour)
		stamp := cutoff.Format(time.RFC3339Nano)
		res, err := tx.ExecContext(ctx, `DELETE FROM events WHERE created_at < ?`, stamp)
		if err != nil {
			return 0, err
		}
		aged, _ := res.RowsAffected()
		removed += aged
		if _, err := tx.ExecContext(ctx, `DELETE FROM audit WHERE created_at < ?`, stamp); err != nil {
			return 0, err
		}
	}

	if err := tx.Commit(); err != nil {
		return 0, err
	}
	return removed, nil
}

// UICard 是一张仪器卡片在界面上的持久化状态。
//
// 只存**一维** sort_order + 每台设备的 preferred_size，不存二维坐标：
// 二维坐标在窗口缩放/混排时会错乱，而一维顺序在 4 列↔2 列切换下完全无损还原。
type UICard struct {
	Instrument    string `json:"instrument"`
	PreferredSize string `json:"preferred_size"`
	SortOrder     int    `json:"sort_order"`
	Hidden        bool   `json:"hidden"`
}

// LoadUICards 读取全部卡片布局。
func (s *Store) LoadUICards(ctx context.Context) ([]UICard, error) {
	rows, err := s.db.QueryContext(ctx,
		`SELECT instrument, preferred_size, sort_order, hidden FROM ui_cards ORDER BY sort_order, instrument`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []UICard
	for rows.Next() {
		var c UICard
		var hidden int
		if err := rows.Scan(&c.Instrument, &c.PreferredSize, &c.SortOrder, &hidden); err != nil {
			return nil, err
		}
		c.Hidden = hidden != 0
		out = append(out, c)
	}
	return out, rows.Err()
}

// SaveUICard 写入一张卡片的布局状态（幂等 upsert）。
func (s *Store) SaveUICard(ctx context.Context, c UICard) error {
	hidden := 0
	if c.Hidden {
		hidden = 1
	}
	_, err := s.db.ExecContext(ctx, `
INSERT INTO ui_cards (instrument, preferred_size, sort_order, hidden, updated_at)
VALUES (?, ?, ?, ?, ?)
ON CONFLICT(instrument) DO UPDATE SET
  preferred_size=excluded.preferred_size,
  sort_order=excluded.sort_order,
  hidden=excluded.hidden,
  updated_at=excluded.updated_at`,
		c.Instrument, c.PreferredSize, c.SortOrder, hidden, time.Now().UTC().Format(time.RFC3339Nano))
	return err
}

// SaveUICardOrder 在单个事务里重排整表（拖放后一次性落盘）。
func (s *Store) SaveUICardOrder(ctx context.Context, cards []UICard) error {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback() }()
	now := time.Now().UTC().Format(time.RFC3339Nano)
	for _, c := range cards {
		hidden := 0
		if c.Hidden {
			hidden = 1
		}
		if _, err := tx.ExecContext(ctx, `
INSERT INTO ui_cards (instrument, preferred_size, sort_order, hidden, updated_at)
VALUES (?, ?, ?, ?, ?)
ON CONFLICT(instrument) DO UPDATE SET
  preferred_size=excluded.preferred_size,
  sort_order=excluded.sort_order,
  hidden=excluded.hidden,
  updated_at=excluded.updated_at`,
			c.Instrument, c.PreferredSize, c.SortOrder, hidden, now); err != nil {
			return err
		}
	}
	return tx.Commit()
}
