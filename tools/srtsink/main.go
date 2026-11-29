// srtsink: SRT listener for tests. Accepts every caller, writes each stream ID to <dir>/<streamid>.ts
// for the first -seconds and prints the received rate once per second.
package main

import (
	"flag"
	"fmt"
	"os"
	"path/filepath"
	"sync/atomic"
	"time"

	srt "github.com/datarhei/gosrt"
)

func main() {
	addr := flag.String("addr", "127.0.0.1:19101", "listen address")
	dir := flag.String("dir", ".", "output folder")
	secs := flag.Int("seconds", 10, "seconds to record per stream")
	flag.Parse()
	ln, err := srt.Listen("srt", *addr, srt.DefaultConfig())
	if err != nil {
		fmt.Println("listen:", err)
		os.Exit(1)
	}
	fmt.Println("listening on", *addr)
	for {
		req, err := ln.Accept2()
		if err != nil {
			continue
		}
		id := req.StreamId()
		conn, err := req.Accept()
		if err != nil {
			continue
		}
		go func() {
			defer conn.Close()
			f, _ := os.Create(filepath.Join(*dir, id+".ts"))
			start := time.Now()
			var total atomic.Int64
			buf := make([]byte, 2048)
			last, lastN := time.Now(), int64(0)
			// Bytes per 100 ms as they arrive, the first 3 s left out.
			var buckets []int64
			for {
				n, err := conn.Read(buf)
				if err != nil {
					fmt.Printf("%s: closed after %d bytes: %v\n", id, total.Load(), err)
					f.Close()
					return
				}
				total.Add(int64(n))
				if since := time.Since(start) - 3*time.Second; since >= 0 {
					k := int(since / (100 * time.Millisecond))
					for len(buckets) <= k {
						buckets = append(buckets, 0)
					}
					buckets[k] += int64(n)
				}
				if f != nil && time.Since(start) < time.Duration(*secs)*time.Second {
					f.Write(buf[:n])
				}
				if time.Since(last) >= time.Second {
					fmt.Printf("%s: %.2f Mbit/s\n", id, float64(total.Load()-lastN)*8/time.Since(last).Seconds()/1e6)
					last, lastN = time.Now(), total.Load()
					if len(buckets) > 11 {
						full := buckets[:len(buckets)-1]
						rate := func(width int) (lo, hi, avg float64) {
							lo = 1e18
							sum, count := 0.0, 0
							for a := 0; a+width <= len(full); a += width {
								var b int64
								for _, x := range full[a : a+width] {
									b += x
								}
								v := float64(b) * 8 / (float64(width) * 0.1) / 1e6
								lo, hi, sum, count = min(lo, v), max(hi, v), sum+v, count+1
							}
							return lo, hi, sum / float64(max(count, 1))
						}
						a, b, avg := rate(10)
						c, d, _ := rate(1)
						fmt.Printf("%s: SUMMARY %.1f s avg %.3f | per 1 s min %.3f max %.3f | per 100 ms min %.3f max %.3f\n", id, float64(len(full))/10, avg, a, b, c, d)
					}
				}
			}
		}()
	}
}
