import sys
# cccheck.py file.ts: continuity counter gaps per PID (null packets and packets without payload skipped)
data = open(sys.argv[1], "rb").read()
off = 0
while off < 188 * 3 and not (data[off] == 0x47 and data[off + 188] == 0x47 and data[off + 376] == 0x47):
    off += 1
print("file", len(data), "bytes, sync at", off)
cc, gaps, sync_lost, count = {}, [], 0, {}
i = off
while i + 188 <= len(data):
    p = data[i:i + 188]
    if p[0] != 0x47:
        sync_lost += 1
        i += 1
        continue
    pid = (p[1] & 0x1F) << 8 | p[2]
    afc = (p[3] >> 4) & 3
    c = p[3] & 0x0F
    disc = afc & 2 and p[4] > 0 and p[5] & 0x80
    count[pid] = count.get(pid, 0) + 1
    if pid != 0x1FFF and afc & 1:
        prev = cc.get(pid)
        if prev is not None and not disc and c != prev and c != (prev + 1) & 15:
            gaps.append((i // 188, pid, prev, c))
        cc[pid] = c
    i += 188
print("packets per PID:", {hex(k): v for k, v in sorted(count.items())})
print("sync lost bytes:", sync_lost, "gaps:", len(gaps))
for g in gaps[:20]:
    print("  packet %d pid %s cc %d -> %d" % (g[0], hex(g[1]), g[2], g[3]))
