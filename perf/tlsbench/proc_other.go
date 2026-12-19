//go:build !windows

package main

import (
	"bufio"
	"fmt"
	"os"
	"strconv"
	"strings"
	"time"
)

// Process accounting on Linux from /proc: utime and stime (CPU time in user and
// kernel mode, in clock ticks of 1/100 s) and VmRSS. No cycle counter and no affinity
// control here: run the processes under taskset instead. This path compiles
// everywhere but has only been exercised on Windows.

type procHandle struct{ pid int }

func openProc(pid int) (procHandle, error) { return procHandle{pid}, nil }

func selfProc() procHandle { return procHandle{os.Getpid()} }

func (p procHandle) cpu() (cpuSample, error) {
	b, err := os.ReadFile(fmt.Sprintf("/proc/%d/stat", p.pid))
	if err != nil {
		return cpuSample{}, err
	}
	s := string(b)
	fields := strings.Fields(s[strings.LastIndexByte(s, ')')+2:])
	if len(fields) < 13 {
		return cpuSample{}, fmt.Errorf("short /proc stat")
	}
	utime, _ := strconv.ParseInt(fields[11], 10, 64)
	stime, _ := strconv.ParseInt(fields[12], 10, 64)
	const tick = 10 * time.Millisecond
	return cpuSample{user: time.Duration(utime) * tick, kernel: time.Duration(stime) * tick}, nil
}

func (p procHandle) setAffinity(uint64) error { return nil }

func (p procHandle) mem() (memSample, error) {
	f, err := os.Open(fmt.Sprintf("/proc/%d/status", p.pid))
	if err != nil {
		return memSample{}, err
	}
	defer f.Close()
	var m memSample
	sc := bufio.NewScanner(f)
	for sc.Scan() {
		line := sc.Text()
		if strings.HasPrefix(line, "VmRSS:") {
			kb, _ := strconv.ParseUint(strings.Fields(line)[1], 10, 64)
			m.workingSet = kb << 10
			m.private = m.workingSet
		}
	}
	return m, nil
}

var clockStart = time.Now()

func nanotime() int64 { return int64(time.Since(clockStart)) }

const clockName = "time.Since (monotonic)"
