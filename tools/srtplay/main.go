// srtplay: SRT listener for tests. Every caller gets the TS file sent in a loop at -mbps (use the rate of the
// recording, for example the muxrate of the tile that wrote it). Counterpart of srtsink for the receiver.
package main

import (
	"flag"
	"fmt"
	"os"
	"time"

	srt "github.com/datarhei/gosrt"
)

func main() {
	addr := flag.String("addr", "127.0.0.1:19102", "listen address")
	file := flag.String("file", "", "TS file to send")
	mbps := flag.Float64("mbps", 4, "send rate in Mbit/s")
	flag.Parse()
	data, err := os.ReadFile(*file)
	if err != nil || len(data) < 188 {
		fmt.Println("file:", err)
		os.Exit(1)
	}
	data = data[:len(data)/1316*1316]
	ln, err := srt.Listen("srt", *addr, srt.DefaultConfig())
	if err != nil {
		fmt.Println("listen:", err)
		os.Exit(1)
	}
	fmt.Println("listening on", *addr, "sending", len(data), "bytes in a loop")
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
		fmt.Printf("caller %q connected\n", id)
		go func() {
			defer conn.Close()
			interval := time.Duration(float64(1316*8) / (*mbps * 1e6) * float64(time.Second))
			next := time.Now()
			for {
				for off := 0; off < len(data); off += 1316 {
					if _, err := conn.Write(data[off : off+1316]); err != nil {
						fmt.Printf("caller %q gone: %v\n", id, err)
						return
					}
					next = next.Add(interval)
					time.Sleep(time.Until(next))
				}
			}
		}()
	}
}
