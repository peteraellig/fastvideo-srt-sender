// Crash report (2026-12-06, Peter: "Absturzursache ins Log"). A native crash of this hidden child process used to show up in
// the program log only as "exit status 0xc0000005". Windows writes nothing to the event log either: the child inherits the
// error mode of the Go parent (SEM_NOGPFAULTERRORBOX, measured 0x8003), so Windows error reporting does not run for it.
// This filter writes ONE line to stderr before the process ends: exception code, module + offset, a few frames of the stack.
// It starts with "ERROR ", so the Go side logs it and shows it in the tile. No heap and no C runtime in the filter: only
// fixed buffers, Win32 calls and WriteFile (the heap may be what broke).
// Not caught: __fastfail / stack buffer overruns (0xC0000409) - they end the process without filters; Go names the code.
#pragma once
#include <windows.h>
#include <cstdlib>
#include <exception>

namespace crash {

inline char* put(char* p, char* end, const char* s) { while (*s && p < end) *p++ = *s++; return p; }
inline char* hex(char* p, char* end, unsigned long long v) {
    char t[17]; int n = 0;
    do { t[n++] = "0123456789abcdef"[v & 15]; v >>= 4; } while (v && n < 16);
    p = put(p, end, "0x");
    while (n && p < end) *p++ = t[--n];
    return p;
}
inline char* num(char* p, char* end, unsigned long v) {
    char t[11]; int n = 0;
    do { t[n++] = char('0' + v % 10); v /= 10; } while (v && n < 10);
    while (n && p < end) *p++ = t[--n];
    return p;
}
// "avcodec-62.dll+0x1a2b3c" for an address, or the bare address outside every module
inline char* where(char* p, char* end, DWORD64 addr) {
    HMODULE m = nullptr;
    if (GetModuleHandleExA(GET_MODULE_HANDLE_EX_FLAG_FROM_ADDRESS | GET_MODULE_HANDLE_EX_FLAG_UNCHANGED_REFCOUNT,
                           reinterpret_cast<LPCSTR>(addr), &m) && m) {
        char path[MAX_PATH]; DWORD n = GetModuleFileNameA(m, path, MAX_PATH);
        const char* name = path;
        for (DWORD i = 0; i < n; ++i) if (path[i] == '\\' || path[i] == '/') name = path + i + 1;
        p = put(p, end, n ? name : "?");
        p = put(p, end, "+");
        return hex(p, end, addr - reinterpret_cast<DWORD64>(m));
    }
    return hex(p, end, addr);
}
inline const char* codeName(DWORD c) {
    switch (c) {
    case EXCEPTION_ACCESS_VIOLATION: return "access violation";
    case EXCEPTION_ILLEGAL_INSTRUCTION: return "illegal instruction";
    case EXCEPTION_INT_DIVIDE_BY_ZERO: return "division by zero";
    case EXCEPTION_STACK_OVERFLOW: return "stack overflow";
    case EXCEPTION_IN_PAGE_ERROR: return "page could not be read";
    case 0xE06D7363: return "unhandled C++ exception";
    default: return "exception";
    }
}
inline void write(const char* s, char* end) {
    DWORD done = 0; HANDLE h = GetStdHandle(STD_ERROR_HANDLE);
    if (h && h != INVALID_HANDLE_VALUE) WriteFile(h, s, DWORD(end - s), &done, nullptr);
}

inline LONG WINAPI filter(EXCEPTION_POINTERS* e) {
    static char buf[1024];
    static volatile LONG once = 0;
    if (InterlockedExchange(&once, 1)) return EXCEPTION_EXECUTE_HANDLER;   // a second thread crashing at the same time
    char* p = buf; char* end = buf + sizeof buf - 2;
    const EXCEPTION_RECORD* r = e->ExceptionRecord;
    p = put(p, end, "ERROR the media process crashed: ");
    p = put(p, end, codeName(r->ExceptionCode));
    p = put(p, end, " ");
    p = hex(p, end, r->ExceptionCode);
    p = put(p, end, " in ");
    p = where(p, end, reinterpret_cast<DWORD64>(r->ExceptionAddress));
    if (r->ExceptionCode == EXCEPTION_ACCESS_VIOLATION && r->NumberParameters >= 2) {
        p = put(p, end, r->ExceptionInformation[0] == 1 ? " writing " : r->ExceptionInformation[0] == 8 ? " executing " : " reading ");
        p = hex(p, end, r->ExceptionInformation[1]);
    }
    p = put(p, end, " thread ");
    p = num(p, end, GetCurrentThreadId());
    // up to 8 frames of the crashed thread, from its own context (x64 unwind data; stops where there is none)
    p = put(p, end, " stack:");
    CONTEXT c = *e->ContextRecord;
    for (int i = 0; i < 8 && c.Rip; ++i) {
        p = put(p, end, " ");
        p = where(p, end, c.Rip);
        DWORD64 base = 0;
        PRUNTIME_FUNCTION f = RtlLookupFunctionEntry(c.Rip, &base, nullptr);
        if (!f) {   // leaf function: the return address is on top of the stack
            if (!c.Rsp) break;
            c.Rip = *reinterpret_cast<DWORD64*>(c.Rsp); c.Rsp += 8;
            continue;
        }
        PVOID data = nullptr; DWORD64 frame = 0;
        RtlVirtualUnwind(UNW_FLAG_NHANDLER, base, c.Rip, f, &c, &data, &frame, nullptr);
    }
    *p++ = '\n';
    write(buf, p);
    return EXCEPTION_EXECUTE_HANDLER;   // the process ends with the exception code as its exit code
}

// Test switch FVS_TEST_CRASH=<seconds>: a deliberate access violation on a worker thread after that time (checks the report
// with every output running; never set in normal use).
inline void testCrash() {
    char v[16]; DWORD n = GetEnvironmentVariableA("FVS_TEST_CRASH", v, sizeof v);
    if (!n || n >= sizeof v) return;
    const DWORD ms = DWORD(atoi(v)) * 1000;
    HANDLE t = CreateThread(nullptr, 0, [](LPVOID arg) -> DWORD {
        Sleep(DWORD(reinterpret_cast<ULONG_PTR>(arg)));
        *static_cast<volatile int*>(nullptr) = 1;
        return 0;
    }, reinterpret_cast<LPVOID>(ULONG_PTR(ms)), 0, nullptr);
    if (t) CloseHandle(t);
}

inline void install() {
    SetUnhandledExceptionFilter(filter);
    std::set_terminate([] {
        static const char msg[] = "ERROR the media process stopped: unhandled C++ error (terminate)\n";
        write(msg, const_cast<char*>(msg) + sizeof msg - 1);
        std::abort();
    });
    testCrash();
}

}  // namespace crash
