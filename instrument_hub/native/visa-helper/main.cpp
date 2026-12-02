// visa-helper: 非 Python 的原生 VISA 通信辅助进程。
//
// 协议：stdin/stdout 逐行文本，参数用 base64 编码，避免转义问题。
//   PING                      -> OK
//   OPEN <b64 resource>       -> OK | ERR <b64 msg>
//   WRITE <b64 data>          -> OK <n>
//   READ <max_bytes>          -> OK <b64 data>
//   QUERY <b64 data>          -> OK <b64 data>
//   CLEAR                     -> OK
//   IFC                       -> OK | ERR
//   CLOSE                     -> OK
//   QUIT                      -> OK
//
// DLL 选择：--dll <path> 显式指定；否则依次尝试
//   VXIPNPPATH\Win64\ktvisa\ktbin\ktvisa32.dll（Keysight 核心，3458A 必需）
//   系统 visa32.dll
// 使用 Keysight 核心时，先 SetDllDirectoryW 套件 bin 并预加载 ioGPIB.dll/ioGpibIntfc.dll。
#define WIN32_LEAN_AND_MEAN
#include <windows.h>
#include <stdio.h>
#include <stdlib.h>
#include <string.h>
#include <string>
#include <vector>

typedef long ViStatus;
typedef unsigned long ViSession;
typedef unsigned long ViUInt32;
typedef unsigned long ViAttr;
typedef unsigned long ViAccessMode;

typedef ViStatus (*PFN_viOpenDefaultRM)(ViSession *);
typedef ViStatus (*PFN_viOpen)(ViSession, const char *, ViAccessMode, ViUInt32, ViSession *);
typedef ViStatus (*PFN_viClose)(ViSession);
typedef ViStatus (*PFN_viWrite)(ViSession, const char *, ViUInt32, ViUInt32 *);
typedef ViStatus (*PFN_viRead)(ViSession, char *, ViUInt32, ViUInt32 *);
typedef ViStatus (*PFN_viClear)(ViSession);
typedef ViStatus (*PFN_viSetAttribute)(ViSession, ViAttr, ViUInt32);
typedef ViStatus (*PFN_viGpibSendIFC)(ViSession);
typedef ViStatus (*PFN_viStatusDesc)(ViSession, ViStatus, char *);

static const ViAttr VI_ATTR_TMO_VALUE = 0x3FFF001A;
static const ViAttr VI_ATTR_TERMCHAR = 0x3FFF0018;
static const ViAttr VI_ATTR_TERMCHAR_EN = 0x3FFF0038;
static const ViStatus VI_SUCCESS_MAX_CNT = 0x3FFF0006;
static const ViStatus VI_SUCCESS_TERM_CHAR = 0x3FFF0005;

static HMODULE g_lib = NULL;
static PFN_viOpenDefaultRM p_viOpenDefaultRM = NULL;
static PFN_viOpen p_viOpen = NULL;
static PFN_viClose p_viClose = NULL;
static PFN_viWrite p_viWrite = NULL;
static PFN_viRead p_viRead = NULL;
static PFN_viClear p_viClear = NULL;
static PFN_viSetAttribute p_viSetAttribute = NULL;
static PFN_viGpibSendIFC p_viGpibSendIFC = NULL;
static PFN_viStatusDesc p_viStatusDesc = NULL;
static ViSession g_rm = 0;
static ViSession g_ses = 0;
static std::string g_dllPath;
static std::string g_suiteBin;

static const char B64[] = "ABCDEFGHIJKLMNOPQRSTUVWXYZabcdefghijklmnopqrstuvwxyz0123456789+/";

static std::string b64encode(const std::string &in) {
    std::string out;
    size_t i = 0;
    while (i + 2 < in.size()) {
        unsigned v = ((unsigned char)in[i] << 16) | ((unsigned char)in[i + 1] << 8) | (unsigned char)in[i + 2];
        out += B64[(v >> 18) & 63]; out += B64[(v >> 12) & 63];
        out += B64[(v >> 6) & 63]; out += B64[v & 63];
        i += 3;
    }
    if (i + 1 == in.size()) {
        unsigned v = ((unsigned char)in[i] << 16);
        out += B64[(v >> 18) & 63]; out += B64[(v >> 12) & 63]; out += "==";
    } else if (i + 2 == in.size()) {
        unsigned v = ((unsigned char)in[i] << 16) | ((unsigned char)in[i + 1] << 8);
        out += B64[(v >> 18) & 63]; out += B64[(v >> 12) & 63]; out += B64[(v >> 6) & 63]; out += "=";
    }
    return out;
}

static int b64val(char c) {
    if (c >= 'A' && c <= 'Z') return c - 'A';
    if (c >= 'a' && c <= 'z') return c - 'a' + 26;
    if (c >= '0' && c <= '9') return c - '0' + 52;
    if (c == '+') return 62;
    if (c == '/') return 63;
    return -1;
}

static std::string b64decode(const std::string &in) {
    std::string out;
    int val = 0, bits = -8;
    for (char c : in) {
        int d = b64val(c);
        if (d < 0) continue;
        val = (val << 6) + d;
        bits += 6;
        if (bits >= 0) {
            out += (char)((val >> bits) & 0xFF);
            bits -= 8;
        }
    }
    return out;
}

static std::string readLine() {
    std::string line;
    int c;
    while ((c = fgetc(stdin)) != EOF) {
        if (c == '\n') break;
        if (c == '\r') continue;
        line += (char)c;
    }
    return line;
}

static void reply(const std::string &s) {
    fwrite(s.data(), 1, s.size(), stdout);
    fputc('\n', stdout);
    fflush(stdout);
}

static void replyErr(const std::string &msg) {
    reply("ERR " + b64encode(msg));
}

// acpToUtf8 把 VISA 库返回的本地化文本（ANSI 代码页）转成 UTF-8。
//
// 为什么必须转（B10）：viStatusDesc 返回的是**当前系统代码页**的字节
// （简体中文 Windows 上是 GBK）。宿主按 UTF-8 解码 → 非法字节 → UI 里
// 显示成 "-1073807343 λ..." 这种乱码。先 MultiByteToWideChar(CP_ACP) 转
// UTF-16，再 WideCharToMultiByte(CP_UTF8) 转 UTF-8，是最稳的两步法
// （直接 CP_ACP→CP_UTF8 也可，但两步更容易在失败时回退）。
static std::string acpToUtf8(const char *src) {
    if (!src || !*src) return std::string();
    int wlen = MultiByteToWideChar(CP_ACP, 0, src, -1, NULL, 0);
    if (wlen <= 0) return std::string(src);
    std::vector<wchar_t> wbuf((size_t)wlen);
    if (MultiByteToWideChar(CP_ACP, 0, src, -1, wbuf.data(), wlen) <= 0) {
        return std::string(src);
    }
    int ulen = WideCharToMultiByte(CP_UTF8, 0, wbuf.data(), -1, NULL, 0, NULL, NULL);
    if (ulen <= 0) return std::string(src);
    std::string out;
    out.resize((size_t)(ulen - 1));
    if (WideCharToMultiByte(CP_UTF8, 0, wbuf.data(), -1, &out[0], ulen, NULL, NULL) <= 0) {
        return std::string(src);
    }
    return out;
}

// statusMeaning 是常见 VISA 状态码的英文释义。
//
// 本地化文本随系统语言变、还可能乱码；英文含义是唯一跨机器稳定的部分，
// 排障与日志都靠它（与 Go 侧 visaStatusMeanings 保持一致）。
static const char *statusMeaning(ViStatus st) {
    switch ((long)st) {
        case -1073807343L: return "VI_ERROR_RSRC_NFOUND: no matching device resource";
        case -1073807342L: return "VI_ERROR_RSRC_BUSY: resource is busy";
        case -1073807341L: return "VI_ERROR_INV_PARAMETER: invalid parameter";
        case -1073807340L: return "VI_ERROR_INV_SESSION: invalid session";
        case -1073807339L: return "VI_ERROR_TMO: timeout";
        case -1073807338L: return "VI_ERROR_NSUP_ATTR: attribute not supported";
        case -1073807332L: return "VI_ERROR_CONN_LOST: connection lost";
        case -1073807330L: return "VI_ERROR_NSUP_OPER: operation not supported";
        case -1073807325L: return "VI_ERROR_IO: I/O error";
        case -1073807323L: return "VI_ERROR_ABORT: operation aborted";
        case -1073807304L: return "VI_ERROR_SYSTEM_ERROR: system error";
        case -1073807300L: return "VI_ERROR_LIBRARY_NFOUND: VISA library not found";
        case -1073807297L: return "VI_ERROR_INV_OBJECT: invalid object";
        case -1073807290L: return "VI_ERROR_ALLOC: allocation failed";
        default: return NULL;
    }
}

static std::string statusText(ViStatus st) {
    char buf[512] = {0};
    if (p_viStatusDesc) {
        p_viStatusDesc(g_rm, st, buf);
    }
    char num[32];
    snprintf(num, sizeof(num), "%ld ", (long)st);
    // 先把本地化文本转成 UTF-8（B10），否则宿主按 UTF-8 解出来是乱码。
    std::string text = std::string(num) + acpToUtf8(buf);
    if (const char *meaning = statusMeaning(st)) {
        text += " (";
        text += meaning;
        text += ")";
    }
    return text;
}

static bool loadDll(const std::string &path) {
    g_lib = LoadLibraryA(path.c_str());
    if (!g_lib) {
        return false;
    }
    g_dllPath = path;
    p_viOpenDefaultRM = (PFN_viOpenDefaultRM)GetProcAddress(g_lib, "viOpenDefaultRM");
    p_viOpen = (PFN_viOpen)GetProcAddress(g_lib, "viOpen");
    p_viClose = (PFN_viClose)GetProcAddress(g_lib, "viClose");
    p_viWrite = (PFN_viWrite)GetProcAddress(g_lib, "viWrite");
    p_viRead = (PFN_viRead)GetProcAddress(g_lib, "viRead");
    p_viClear = (PFN_viClear)GetProcAddress(g_lib, "viClear");
    p_viSetAttribute = (PFN_viSetAttribute)GetProcAddress(g_lib, "viSetAttribute");
    p_viGpibSendIFC = (PFN_viGpibSendIFC)GetProcAddress(g_lib, "viGpibSendIFC");
    p_viStatusDesc = (PFN_viStatusDesc)GetProcAddress(g_lib, "viStatusDesc");
    return p_viOpenDefaultRM && p_viOpen && p_viWrite && p_viRead;
}

static std::string dirName(const std::string &path) {
    size_t pos = path.find_last_of("\\/");
    return pos == std::string::npos ? std::string() : path.substr(0, pos);
}

static bool fileExists(const std::string &path) {
    DWORD attr = GetFileAttributesA(path.c_str());
    return attr != INVALID_FILE_ATTRIBUTES && !(attr & FILE_ATTRIBUTE_DIRECTORY);
}

static bool dirExists(const std::string &path) {
    DWORD attr = GetFileAttributesA(path.c_str());
    return attr != INVALID_FILE_ATTRIBUTES && (attr & FILE_ATTRIBUTE_DIRECTORY);
}

static std::string envVar(const char *name) {
    char buf[2048] = {0};
    DWORD n = GetEnvironmentVariableA(name, buf, sizeof(buf));
    return n > 0 ? std::string(buf) : std::string();
}

// Keysight IO Libraries Suite 的 bin 目录（按环境变量派生，**不写死盘符**）。
static std::vector<std::string> keysightSuiteDirs() {
    std::vector<std::string> out;
    const char *envs[] = {"ProgramFiles", "ProgramW6432", "ProgramFiles(x86)"};
    for (const char *env : envs) {
        std::string base = envVar(env);
        if (base.empty()) continue;
        std::string suite = base + "\\Keysight\\IO Libraries Suite";
        std::string bin = suite + "\\bin";
        if (dirExists(bin)) out.push_back(bin);
        if (dirExists(suite)) out.push_back(suite);
    }
    return out;
}

// prepareGpibSupport 是 GPIB 能打开的前提（2026-11-30 实测教训）：
// 只 SetDllDirectory 到 ktbin 并加载 visa32.dll 时，viOpen("GPIB0::9::INSTR") 报
// VI_ERROR_RSRC_NFOUND(-1073807343)——"系统里没有匹配的设备资源"，因为 GPIB 护照
// （ioGPIB.dll）根本没被加载。必须先 SetDllDirectoryA(套件 bin) 再预加载
// ioGPIB.dll / ioGpibIntfc.dll，与 Python 版 keysight_3458a/transport.py 同因。
static void prepareGpibSupport() {
    std::vector<std::string> dirs = keysightSuiteDirs();
    std::string suiteBin;
    for (const auto &d : dirs) {
        if (d.size() >= 4 && d.compare(d.size() - 4, 4, "\\bin") == 0) {
            suiteBin = d;
            break;
        }
    }
    if (!suiteBin.empty()) {
        g_suiteBin = suiteBin;
        SetDllDirectoryA(suiteBin.c_str());
    }
    const char *libs[] = {"ioGPIB.dll", "ioGpibIntfc.dll"};
    for (const char *lib : libs) {
        bool ok = false;
        for (const auto &d : dirs) {
            std::string path = d + "\\" + lib;
            if (fileExists(path)) {
                HMODULE m = LoadLibraryA(path.c_str());
                if (getenv("VISA_HELPER_DEBUG")) {
                    fprintf(stderr, "[visa-helper] load %s -> %p (err=%lu)\n", path.c_str(), (void *)m, m ? 0UL : GetLastError());
                }
                ok = (m != NULL);
                break;
            }
        }
        if (!ok && getenv("VISA_HELPER_DEBUG")) {
            fprintf(stderr, "[visa-helper] %s not loaded from %zu dirs\n", lib, dirs.size());
        }
    }
}

static bool initVisa(const std::string &explicitDll) {
    // 无论 DLL 是显式指定还是自动探测，GPIB 护照都必须先准备好。
    prepareGpibSupport();
    if (!explicitDll.empty()) {
        if (!loadDll(explicitDll)) return false;
    } else {
        char vxipnp[1024] = {0};
        DWORD n = sizeof(vxipnp);
        bool loaded = false;
        if (RegGetValueA(HKEY_LOCAL_MACHINE, "SOFTWARE\\VXIPNP_Alliance\\VXIPNP\\CurrentVersion",
                         "VXIPNPPATH", RRF_RT_REG_SZ, NULL, vxipnp, &n) == ERROR_SUCCESS) {
            std::string base(vxipnp);
            std::string ktbin = base + "Win64\\ktvisa\\ktbin\\";
            // 优先 ktbin 的 visa32.dll：它是带资源发现与 GPIB 护照的完整实现；
            // ktvisa32.dll 只是 VISA 核心，viOpen 找不到 GPIB 资源。
            if (fileExists(ktbin + "visa32.dll") && loadDll(ktbin + "visa32.dll")) {
                loaded = true;
            } else if (fileExists(ktbin + "ktvisa32.dll") && loadDll(ktbin + "ktvisa32.dll")) {
                loaded = true;
            }
        }
        if (!loaded) {
            if (!loadDll("visa32.dll")) {
                return false;
            }
        }
    }
    // 注意：**不要**把 DLL 搜索目录改到 VISA DLL 自己的目录（ktbin）。
    // viOpenDefaultRM/viOpen 是延迟加载护照与 ioRM.dll 的，它们住在套件 bin 里；
    // 把 SetDllDirectory 覆盖成 ktbin 会让 GPIB 护照虽然 LoadLibrary 成功、
    // viOpen 却仍报 VI_ERROR_RSRC_NFOUND(-1073807343)。Python 版全程只设套件 bin，
    // 这里保持一致（2026-11-30 实测：改成 ktbin 就是打不开 GPIB 的直接原因）。
    if (g_suiteBin.empty()) {
        std::string dir = dirName(g_dllPath);
        if (!dir.empty()) {
            SetDllDirectoryA(dir.c_str());
        }
    }
    if (!g_lib) return false;
    if (p_viOpenDefaultRM(&g_rm) < 0) {
        return false;
    }
    return true;
}

static void closeSession() {
    if (g_ses && p_viClose) {
        p_viClose(g_ses);
        g_ses = 0;
    }
    if (g_rm && p_viClose) {
        p_viClose(g_rm);
        g_rm = 0;
    }
}


// blockSatisfied 判断已收到的原始字节是否足以判定"块已读完"。
//
// IEEE-488.2 块格式：`#<d><d 位长度><payload>`；`#0` 表示无长度声明（靠 EOI）。
// 二进制块没有行终止符，VI_SUCCESS_MAX_CNT 会一直返回——必须靠块头长度判断
// 读满没有，否则会在大块上死循环或在 64KB 处截断。
static bool blockSatisfied(const std::string &raw) {
    if (raw.size() < 2) return false;
    // ① IEEE-488.2 块：`#<d><d 位长度><payload>`
    if (raw[0] == '#') {
        char d = raw[1];
        if (d < '0' || d > '9') return true;
        int ndigits = d - '0';
        if (ndigits == 0) return false;                    // #0：无长度，只能靠 EOI/超时
        if ((int)raw.size() < 2 + ndigits) return false;   // 头还没读全
        long size = atol(raw.substr(2, ndigits).c_str());
        return (long)raw.size() >= 2 + ndigits + size;
    }
    // ② 裸 BMP：首两字节 'BM'，偏移 2 处是 4 字节小端文件大小。
    //    SDS 的 `PRIN? BMP` 就是这种——不带块头，只能靠 BMP 头判长度
    //    （实测：不带判据会在第一个 64KB 就"读完"，图是坏的）。
    if (raw.size() >= 6 && raw[0] == 'B' && raw[1] == 'M') {
        unsigned long size = (unsigned char)raw[2] | ((unsigned char)raw[3] << 8) |
                             ((unsigned char)raw[4] << 16) | ((unsigned long)(unsigned char)raw[5] << 24);
        // 实测 SDS 的 BMP 声明长度比实际少 1 字节（2457658 vs 2457659），
        // 按 >= size-1 判定，避免为 1 个字节一直读到超时。
        return (unsigned long)raw.size() + 1 >= size;
    }
    // ③ 其它：交给 TERM_CHAR（文本行）
    return true;
}

int main(int argc, char **argv) {
    std::string dll;
    long timeoutMs = 10000;
    for (int i = 1; i < argc; ++i) {
        if (strcmp(argv[i], "--dll") == 0 && i + 1 < argc) {
            dll = argv[++i];
        } else if (strcmp(argv[i], "--timeout-ms") == 0 && i + 1 < argc) {
            timeoutMs = atol(argv[++i]);
        }
    }
    if (!initVisa(dll)) {
        reply("ERR " + b64encode("VISA init failed: " + (g_dllPath.empty() ? std::string("no DLL") : g_dllPath)));
        return 1;
    }
    reply("READY " + b64encode(g_dllPath));
    std::string line;
    while (!(line = readLine()).empty() || !feof(stdin)) {
        if (line.empty()) {
            if (feof(stdin)) break;
            continue;
        }
        size_t sp = line.find(' ');
        std::string cmd = sp == std::string::npos ? line : line.substr(0, sp);
        std::string arg = sp == std::string::npos ? std::string() : line.substr(sp + 1);
        if (cmd == "PING") {
            reply("OK");
        } else if (cmd == "OPEN") {
            std::string resource = b64decode(arg);
            closeSession();
            if (p_viOpenDefaultRM(&g_rm) < 0) { replyErr("viOpenDefaultRM failed"); continue; }
            ViStatus st = p_viOpen(g_rm, resource.c_str(), 0, 0, &g_ses);
            if (st < 0) { replyErr("viOpen(" + resource + "): " + statusText(st)); closeSession(); continue; }
            if (p_viSetAttribute) {
                p_viSetAttribute(g_ses, VI_ATTR_TMO_VALUE, (ViUInt32)timeoutMs);
                p_viSetAttribute(g_ses, VI_ATTR_TERMCHAR, 0x0A);
                p_viSetAttribute(g_ses, VI_ATTR_TERMCHAR_EN, 1);
            }
            reply("OK");
        } else if (cmd == "WRITE") {
            if (!g_ses) { replyErr("no session"); continue; }
            std::string data = b64decode(arg);
            if (data.empty() || data.back() != '\n') data += '\n';
            ViUInt32 written = 0;
            ViStatus st = p_viWrite(g_ses, data.data(), (ViUInt32)data.size(), &written);
            if (st < 0) { replyErr("viWrite: " + statusText(st)); continue; }
            reply("OK " + std::to_string((unsigned long)written));
        } else if (cmd == "READ" || cmd == "QUERY" || cmd == "BLOCK") {
            if (!g_ses) { replyErr("no session"); continue; }
            // BLOCK 用于二进制块（波形/截图）：<b64 cmd> <maxBytes>，按 IEEE-488.2 块头
            // 声明的长度循环读满。QUERY 的响应是文本行，但仍允许可选的 maxBytes。
            long maxBytes = 65536;
            std::string payload = arg;
            size_t sp2 = arg.find(' ');
            if (cmd == "BLOCK" && sp2 != std::string::npos) {
                payload = arg.substr(0, sp2);
                maxBytes = atol(arg.substr(sp2 + 1).c_str());
            } else if (cmd == "READ") {
                maxBytes = atol(arg.c_str());
            } else if (cmd == "QUERY" && sp2 != std::string::npos) {
                payload = arg.substr(0, sp2);
                maxBytes = atol(arg.substr(sp2 + 1).c_str());
            }
            if (maxBytes <= 0 || maxBytes > (16 << 20)) maxBytes = 65536;
            if (cmd == "QUERY" || cmd == "BLOCK") {
                std::string data = b64decode(payload);
                if (data.empty() || data.back() != '\n') data += '\n';
                ViUInt32 written = 0;
                ViStatus wst = p_viWrite(g_ses, data.data(), (ViUInt32)data.size(), &written);
                if (wst < 0) { replyErr("viWrite: " + statusText(wst)); continue; }
            }
            // 二进制块读（BLOCK）必须关掉行终止符：WAV:DATA? 的 int16 载荷里
            // 天然含 0x0A 字节，TERMCHAR_EN=1 会让 viRead 在那里就返回
            // VI_SUCCESS_TERM_CHAR（实测：要 2592 字节只拿到 24 字节）。
            // 块读只靠 EOI / 块头长度 / maxBytes 收场。
            bool restoreTerm = false;
            if (cmd == "BLOCK" && p_viSetAttribute) {
                ViStatus tst = p_viSetAttribute(g_ses, VI_ATTR_TERMCHAR_EN, 0);
                restoreTerm = (tst >= 0);
            }
            std::string out;
            bool failed = false;
            for (int rounds = 0; rounds < 256; ++rounds) {
                char buf[65536];
                ViUInt32 got = 0;
                ViStatus st = p_viRead(g_ses, buf, (ViUInt32)sizeof(buf), &got);
                if (got) out.append(buf, got);
                if (st == VI_SUCCESS_TERM_CHAR) break;
                if (st == VI_SUCCESS_MAX_CNT) {
                    if ((long)out.size() >= maxBytes) break;
                    // 二进制块：块头声明了长度就必须读满，否则调用方拿到截断数据
                    // （实测：MHO 整屏 PNG 97KB，单次 read 只给 6 字节；SDS BMP
                    // 1.15MB 在 64KB 处被截断，图会是坏的）。
                    if (blockSatisfied(out)) break;
                    continue;
                }
                if (st < 0) {
                    if (!out.empty()) break;  // 超时但有数据：按已读返回
                    replyErr("viRead: " + statusText(st));
                    failed = true;
                    break;
                }
                break;
            }
            if (restoreTerm) p_viSetAttribute(g_ses, VI_ATTR_TERMCHAR_EN, 1);
            if (failed) continue;
            if (out.empty()) {
                replyErr("empty response");
                continue;
            }
            if (out.size() > (size_t)maxBytes) out.resize(maxBytes);
            reply("OK " + b64encode(out));
        } else if (cmd == "CLEAR") {
            if (g_ses && p_viClear) p_viClear(g_ses);
            reply("OK");
        } else if (cmd == "IFC") {
            ViStatus st = -1;
            if (p_viGpibSendIFC) {
                st = p_viGpibSendIFC(g_ses ? g_ses : g_rm);
            }
            if (st < 0) replyErr("viGpibSendIFC: " + statusText(st));
            else reply("OK");
        } else if (cmd == "CLOSE") {
            closeSession();
            reply("OK");
        } else if (cmd == "QUIT") {
            reply("OK");
            break;
        } else {
            replyErr("unknown command");
        }
    }
    closeSession();
    return 0;
}
