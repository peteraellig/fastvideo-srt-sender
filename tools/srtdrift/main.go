// srtdrift: SRT listener that measures how the streams run against each other over a long time.
// For every video picture it takes "arrival time (this PC) minus time stamp in the stream (PTS)". The absolute
// value means nothing, because every stream has its own time base; what counts is how it CHANGES: for one stream
// against the PC clock, and between two streams.
//
//	srtdrift -addr 127.0.0.1:19160 -minutes 60 -csv drift.csv -report drift.txt
package main

import (
	"flag"
	"fmt"
	"math"
	"os"
	"sort"
	"strings"
	"sync"
	"time"

	srt "github.com/datarhei/gosrt"
)

const window = 10 * time.Second

type stream struct {
	samples map[int][]float64 // window number -> arrival minus PTS in seconds
	first   float64           // PTS of the first picture, to unwrap
	lastPTS float64
	wraps   float64
	started bool
	count   int
	breaks  int // reconnects
}

var (
	mu      sync.Mutex
	streams = map[string]*stream{}
	start   = time.Now()
)

// videoPTS returns the PTS (seconds) of a video PES packet that starts in this TS packet.
func videoPTS(p []byte) (float64, bool) {
	if len(p) < 188 || p[0] != 0x47 || p[1]&0x40 == 0 {
		return 0, false
	}
	off := 4
	if p[3]&0x20 != 0 {
		off = 5 + int(p[4])
	}
	if off+14 > 188 || p[off] != 0 || p[off+1] != 0 || p[off+2] != 1 || p[off+3] < 0xE0 || p[off+3] > 0xEF || p[off+7]&0x80 == 0 {
		return 0, false
	}
	q := p[off+9 : off+14]
	v := uint64(q[0]>>1&7)<<30 | uint64(q[1])<<22 | uint64(q[2]>>1)<<15 | uint64(q[3])<<7 | uint64(q[4]>>1)
	return float64(v) / 90000, true
}

func add(id string, pts, arrival float64) {
	mu.Lock()
	defer mu.Unlock()
	s := streams[id]
	if s.started && pts+s.wraps < s.lastPTS-40000 {
		s.wraps += float64(uint64(1)<<33) / 90000
	}
	pts += s.wraps
	s.started, s.lastPTS = true, pts
	k := int(arrival / window.Seconds())
	s.samples[k] = append(s.samples[k], arrival-pts)
	s.count++
}

func median(v []float64) float64 {
	c := append([]float64(nil), v...)
	sort.Float64s(c)
	return c[len(c)/2]
}

// fit returns the slope (per second) of a straight line through the points.
func fit(x, y []float64) float64 {
	n := float64(len(x))
	var sx, sy, sxx, sxy float64
	for i := range x {
		sx, sy, sxx, sxy = sx+x[i], sy+y[i], sxx+x[i]*x[i], sxy+x[i]*y[i]
	}
	if d := n*sxx - sx*sx; d != 0 {
		return (n*sxy - sx*sy) / d
	}
	return 0
}

func mean(v []float64) float64 {
	s := 0.0
	for _, x := range v {
		s += x
	}
	return s / float64(len(v))
}

// describe: the change of a series (seconds) over the measurement, in milliseconds.
func describe(name string, x, y []float64) string {
	n := min(30, len(y)/4) // first and last five minutes (or a quarter)
	if n < 1 {
		return name + ": too few values\n"
	}
	change := mean(y[len(y)-n:]) - mean(y[:n])
	slope := fit(x, y)
	line := make([]float64, len(y))
	mx, my := mean(x), mean(y)
	lo, hi, rest := math.Inf(1), math.Inf(-1), 0.0
	for i := range y {
		line[i] = my + slope*(x[i]-mx)
		rest += (y[i] - line[i]) * (y[i] - line[i])
		lo, hi = math.Min(lo, y[i]), math.Max(hi, y[i])
	}
	return fmt.Sprintf("%-28s trend %+8.2f ms per hour (%+.1f ppm) | end minus start %+7.1f ms | range %6.1f ms | scatter around the trend %5.1f ms\n",
		name, slope*3600*1000, slope*1e6, change*1000, (hi-lo)*1000, math.Sqrt(rest/float64(len(y)))*1000)
}

func report(csvPath string, skip int) string {
	mu.Lock()
	defer mu.Unlock()
	var ids []string
	for id := range streams {
		ids = append(ids, id)
	}
	sort.Strings(ids)
	series := map[string]map[int]float64{}
	var csv strings.Builder
	csv.WriteString("seconds,stream,pictures,min_ms,median_ms,max_ms\n")
	last := int(time.Since(start) / window)
	var out strings.Builder
	for _, id := range ids {
		s := streams[id]
		var keys []int
		for k := range s.samples {
			if k < last {
				keys = append(keys, k)
			}
		}
		sort.Ints(keys)
		series[id] = map[int]float64{}
		var x, y []float64
		var base float64
		have := false
		for _, k := range keys {
			m := median(s.samples[k])
			if !have && k >= skip {
				base, have = m, true
			}
			if !have {
				continue
			}
			c := append([]float64(nil), s.samples[k]...)
			sort.Float64s(c)
			fmt.Fprintf(&csv, "%d,%s,%d,%.2f,%.2f,%.2f\n", k*int(window.Seconds()), id, len(c), (c[0]-base)*1000, (m-base)*1000, (c[len(c)-1]-base)*1000)
			series[id][k] = m - base
			x = append(x, float64(k)*window.Seconds())
			y = append(y, m-base)
		}
		fmt.Fprintf(&out, "%s: %d pictures, %d windows of 10 s, %d reconnects\n", id, s.count, len(y), s.breaks)
		if len(y) > 1 {
			out.WriteString("  " + describe("against the PC clock", x, y))
		}
	}
	out.WriteString("\nbetween two streams (change since the start of the measurement):\n")
	for i := 0; i < len(ids); i++ {
		for j := i + 1; j < len(ids); j++ {
			var keys []int
			for k := range series[ids[i]] {
				if _, ok := series[ids[j]][k]; ok {
					keys = append(keys, k)
				}
			}
			sort.Ints(keys)
			var x, y []float64
			for _, k := range keys {
				x = append(x, float64(k)*window.Seconds())
				y = append(y, series[ids[i]][k]-series[ids[j]][k])
			}
			if len(y) > 1 {
				out.WriteString("  " + describe(ids[i]+" - "+ids[j], x, y))
			}
		}
	}
	os.WriteFile(csvPath, []byte(csv.String()), 0o644)
	return out.String()
}

func main() {
	addr := flag.String("addr", "127.0.0.1:19160", "listen address")
	minutes := flag.Float64("minutes", 60, "duration of the measurement")
	csvPath := flag.String("csv", "drift.csv", "values per 10 s window")
	reportPath := flag.String("report", "drift.txt", "result, renewed every minute")
	flag.Parse()
	ln, err := srt.Listen("srt", *addr, srt.DefaultConfig())
	if err != nil {
		fmt.Println("listen:", err)
		os.Exit(1)
	}
	go func() {
		for {
			req, err := ln.Accept2()
			if err != nil {
				return
			}
			id := req.StreamId()
			conn, err := req.Accept()
			if err != nil {
				continue
			}
			mu.Lock()
			if streams[id] == nil {
				streams[id] = &stream{samples: map[int][]float64{}}
			} else {
				streams[id].breaks++
				streams[id].started = false
			}
			mu.Unlock()
			go func() {
				buf := make([]byte, 2048)
				for {
					n, err := conn.Read(buf)
					if err != nil {
						return
					}
					arrival := time.Since(start).Seconds()
					for off := 0; off+188 <= n; off += 188 {
						if pts, ok := videoPTS(buf[off : off+188]); ok {
							add(id, pts, arrival)
						}
					}
				}
			}()
		}
	}()
	// The measurement starts 60 s after the program start: encoder check and settling are left out.
	const skip = 6
	end := start.Add(time.Duration(*minutes*float64(time.Minute)) + skip*window)
	for time.Now().Before(end) {
		time.Sleep(min(time.Minute, time.Until(end)+time.Second))
		text := fmt.Sprintf("measured %.1f minutes\n\n", math.Max(0, (time.Since(start)-skip*window).Minutes())) + report(*csvPath, skip)
		os.WriteFile(*reportPath, []byte(text), 0o644)
	}
	fmt.Println("done")
}
