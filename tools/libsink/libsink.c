/* libsink: SRT listener on libsrt (srt.dll) for tests. Writes the first N seconds to a file, prints rate and stats. */
#include <stdio.h>
#include <stdlib.h>
#include <string.h>
#include <winsock2.h>
#include <ws2tcpip.h>
#include <windows.h>
#include "srt/srt.h"

int main(int argc, char** argv) {
    int port = argc > 1 ? atoi(argv[1]) : 19101;
    const char* path = argc > 2 ? argv[2] : "libsink.ts";
    int secs = argc > 3 ? atoi(argv[3]) : 20;
    srt_startup();
    SRTSOCKET l = srt_create_socket();
    int live = SRTT_LIVE; srt_setsockflag(l, SRTO_TRANSTYPE, &live, sizeof live);
    int lat = 500; srt_setsockflag(l, SRTO_LATENCY, &lat, sizeof lat);
    struct sockaddr_in sa; memset(&sa, 0, sizeof sa);
    sa.sin_family = AF_INET; sa.sin_port = htons((u_short)port); inet_pton(AF_INET, "127.0.0.1", &sa.sin_addr);
    if (srt_bind(l, (struct sockaddr*)&sa, sizeof sa) < 0 || srt_listen(l, 1) < 0) { printf("listen: %s\n", srt_getlasterror_str()); return 1; }
    printf("listening on %d\n", port); fflush(stdout);
    SRTSOCKET c = srt_accept(l, NULL, NULL);
    if (c < 0) { printf("accept: %s\n", srt_getlasterror_str()); return 1; }
    FILE* f = fopen(path, "wb");
    char buf[1500];
    ULONGLONG start = GetTickCount64(), last = start; long long total = 0, lastTotal = 0;
    for (;;) {
        int n = srt_recvmsg(c, buf, sizeof buf);
        if (n < 0) { printf("closed: %s\n", srt_getlasterror_str()); break; }
        total += n;
        ULONGLONG now = GetTickCount64();
        if (f && now - start < (ULONGLONG)secs * 1000) fwrite(buf, 1, n, f);
        else if (f) { fclose(f); f = NULL; }
        if (now - last >= 1000) {
            SRT_TRACEBSTATS st; srt_bstats(c, &st, 0);
            printf("%.2f Mbit/s recv %lld lost %d dropped %d retrans %d buf %d ms\n", (total - lastTotal) * 8.0 / ((now - last) / 1000.0) / 1e6,
                   (long long)st.pktRecvTotal, st.pktRcvLossTotal, st.pktRcvDropTotal, st.pktRcvRetrans, st.msRcvBuf);
            fflush(stdout);
            last = now; lastTotal = total;
        }
    }
    if (f) fclose(f);
    return 0;
}
