package main

import (
	"os"
	"testing"
	"time"
)

// TestTSWatchCapture runs over a recorded stream (FV_TS_TEST = path of a .ts written by tools/srtsink): key pictures
// are found, a complete stream has no gap, a dropped SRT payload gives one.
func TestTSWatchCapture(t *testing.T) {
	path := os.Getenv("FV_TS_TEST")
	if path == "" {
		t.Skip("FV_TS_TEST not set")
	}
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	run := func(dropAt int) (gaps, keys int) {
		w := newTSWatch()
		for i, n := 0, 0; i < len(data); i, n = i+1316, n+1 {
			end := min(i+1316, len(data))
			if dropAt >= 0 && n >= dropAt && n < dropAt+20 { // 20 payloads: one alone may hold only padding
				continue
			}
			g, k := w.scan(data[i:end])
			if g {
				gaps++
			}
			if k {
				keys++
			}
		}
		return
	}
	gaps, keys := run(-1)
	t.Logf("complete: %d gaps, %d payloads with a key picture", gaps, keys)
	if gaps != 0 || keys == 0 {
		t.Fatalf("complete stream: %d gaps, %d keys", gaps, keys)
	}
	gaps, _ = run(5000)
	if gaps == 0 {
		t.Fatal("a dropped payload was not noticed")
	}
}

func TestKeyRequestAndLimiter(t *testing.T) {
	if !isKeyRequest(keyRequestMsg) || isKeyRequest([]byte{0x47, 0, 0}) {
		t.Fatal("isKeyRequest")
	}
	var l keyLimiter
	now := time.Now()
	if !l.allow(now, time.Second) || l.allow(now.Add(500*time.Millisecond), time.Second) || !l.allow(now.Add(1100*time.Millisecond), time.Second) {
		t.Fatal("limiter")
	}
}
