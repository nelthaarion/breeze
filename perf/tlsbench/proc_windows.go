//go:build windows

package main

import (
	"syscall"
	"time"
	"unsafe"
)

// Process accounting on Windows.
//
// CPU: GetProcessTimes returns the CPU time charged to the process's threads in user
// and in kernel mode (100 ns units; Windows samples it at the scheduler tick, so it is
// only meaningful over runs of seconds). QueryProcessCycleTime returns the processor
// cycles its threads used, counted precisely. Neither is wall time spent inside system
// calls, and neither counts time a thread was blocked or idle.
//
// Latency: QueryPerformanceCounter, because time.Now's monotonic reading advances in
// steps of about half a millisecond on this platform.

var (
	kernel32                    = syscall.NewLazyDLL("kernel32.dll")
	procQueryProcessCycleTime   = kernel32.NewProc("QueryProcessCycleTime")
	procSetProcessAffinityMask  = kernel32.NewProc("SetProcessAffinityMask")
	procK32GetProcessMemoryInfo = kernel32.NewProc("K32GetProcessMemoryInfo")
	procQueryPerformanceCounter = kernel32.NewProc("QueryPerformanceCounter")
	procQueryPerformanceFreq    = kernel32.NewProc("QueryPerformanceFrequency")
)

const (
	processQueryLimitedInformation = 0x1000
	processSetInformation          = 0x0200
)

type procHandle struct{ h syscall.Handle }

func openProc(pid int) (procHandle, error) {
	h, err := syscall.OpenProcess(processQueryLimitedInformation|processSetInformation, false, uint32(pid))
	return procHandle{h}, err
}

func selfProc() procHandle {
	h, _ := syscall.GetCurrentProcess()
	return procHandle{h}
}

func filetime(f syscall.Filetime) time.Duration {
	return time.Duration((int64(f.HighDateTime)<<32 | int64(f.LowDateTime)) * 100)
}

func (p procHandle) cpu() (cpuSample, error) {
	var creation, exit, kernel, user syscall.Filetime
	if err := syscall.GetProcessTimes(p.h, &creation, &exit, &kernel, &user); err != nil {
		return cpuSample{}, err
	}
	var cycles uint64
	if r, _, err := procQueryProcessCycleTime.Call(uintptr(p.h), uintptr(unsafe.Pointer(&cycles))); r == 0 {
		return cpuSample{}, err
	}
	return cpuSample{user: filetime(user), kernel: filetime(kernel), cycles: cycles}, nil
}

func (p procHandle) setAffinity(mask uint64) error {
	if r, _, err := procSetProcessAffinityMask.Call(uintptr(p.h), uintptr(mask)); r == 0 {
		return err
	}
	return nil
}

type processMemoryCountersEx struct {
	cb                         uint32
	pageFaultCount             uint32
	peakWorkingSetSize         uintptr
	workingSetSize             uintptr
	quotaPeakPagedPoolUsage    uintptr
	quotaPagedPoolUsage        uintptr
	quotaPeakNonPagedPoolUsage uintptr
	quotaNonPagedPoolUsage     uintptr
	pagefileUsage              uintptr
	peakPagefileUsage          uintptr
	privateUsage               uintptr
}

func (p procHandle) mem() (memSample, error) {
	var m processMemoryCountersEx
	m.cb = uint32(unsafe.Sizeof(m))
	if r, _, err := procK32GetProcessMemoryInfo.Call(uintptr(p.h), uintptr(unsafe.Pointer(&m)), uintptr(m.cb)); r == 0 {
		return memSample{}, err
	}
	return memSample{workingSet: uint64(m.workingSetSize), private: uint64(m.privateUsage)}, nil
}

var qpcFreq int64

func init() {
	_, _, _ = procQueryPerformanceFreq.Call(uintptr(unsafe.Pointer(&qpcFreq)))
}

// nanotime is a high-resolution monotonic clock in nanoseconds.
func nanotime() int64 {
	var c int64
	_, _, _ = procQueryPerformanceCounter.Call(uintptr(unsafe.Pointer(&c)))
	return c/qpcFreq*1e9 + c%qpcFreq*1e9/qpcFreq
}

const clockName = "QueryPerformanceCounter"
