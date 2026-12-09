// Package procstat sums CPU time, RSS and thread counts over a process group from /proc.
package procstat

import (
	"bytes"
	"os"
	"strconv"
)

const clkTck = 100 // USER_HZ on Linux

var pageSize = int64(os.Getpagesize())

// Usage is a point-in-time snapshot for a set of processes.
type Usage struct {
	UserNs   int64
	SystemNs int64
	RSSBytes int64
	Threads  int
	Procs    int
}

// Group returns the summed usage of every live process whose process-group id is pgid.
// CPU time of processes that already exited is not included.
func Group(pgid int) (Usage, error) {
	var u Usage
	d, err := os.Open("/proc")
	if err != nil {
		return u, err
	}
	defer d.Close()
	names, err := d.Readdirnames(-1)
	if err != nil {
		return u, err
	}
	for _, n := range names {
		if n[0] < '0' || n[0] > '9' {
			continue
		}
		b, err := os.ReadFile("/proc/" + n + "/stat")
		if err != nil {
			continue
		}
		f, ok := statFields(b)
		if !ok || f.pgrp != pgid {
			continue
		}
		u.UserNs += f.utime * (1e9 / clkTck)
		u.SystemNs += f.stime * (1e9 / clkTck)
		u.RSSBytes += f.rssPages * pageSize
		u.Threads += f.threads
		u.Procs++
	}
	return u, nil
}

// Self returns usage of the calling process.
func Self() (Usage, error) {
	b, err := os.ReadFile("/proc/self/stat")
	if err != nil {
		return Usage{}, err
	}
	f, _ := statFields(b)
	return Usage{
		UserNs: f.utime * (1e9 / clkTck), SystemNs: f.stime * (1e9 / clkTck),
		RSSBytes: f.rssPages * pageSize, Threads: f.threads, Procs: 1,
	}, nil
}

type stat struct {
	pgrp                   int
	utime, stime, rssPages int64
	threads                int
}

// statFields parses /proc/<pid>/stat. Fields after "(comm)" start at field 3 (state).
func statFields(b []byte) (stat, bool) {
	i := bytes.LastIndexByte(b, ')')
	if i < 0 || i+2 >= len(b) {
		return stat{}, false
	}
	fs := bytes.Fields(b[i+2:])
	// fs[0]=state(3) fs[2]=pgrp(5) fs[11]=utime(14) fs[12]=stime(15) fs[17]=num_threads(20) fs[21]=rss(24)
	if len(fs) < 22 {
		return stat{}, false
	}
	atoi := func(x []byte) int64 { n, _ := strconv.ParseInt(string(x), 10, 64); return n }
	return stat{
		pgrp:     int(atoi(fs[2])),
		utime:    atoi(fs[11]),
		stime:    atoi(fs[12]),
		threads:  int(atoi(fs[17])),
		rssPages: atoi(fs[21]),
	}, true
}
