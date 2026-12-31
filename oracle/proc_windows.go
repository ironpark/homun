//go:build windows

package oracle

import (
	"os/exec"
	"sync"
	"syscall"
	"unsafe"
)

const (
	jobObjectExtendedLimitInformation = 9
	jobObjectLimitKillOnJobClose      = 0x00002000
	processSetQuota                   = 0x0100
	processTerminate                  = 0x0001
)

var (
	kernel32               = syscall.NewLazyDLL("kernel32.dll")
	procCreateJobObjectW   = kernel32.NewProc("CreateJobObjectW")
	procSetInfoJobObject   = kernel32.NewProc("SetInformationJobObject")
	procAssignProcessToJob = kernel32.NewProc("AssignProcessToJobObject")
	procTerminateJobObject = kernel32.NewProc("TerminateJobObject")
	procOpenProcess        = kernel32.NewProc("OpenProcess")
)

type ioCounters struct {
	ReadOperationCount  uint64
	WriteOperationCount uint64
	OtherOperationCount uint64
	ReadTransferCount   uint64
	WriteTransferCount  uint64
	OtherTransferCount  uint64
}

type jobObjectBasicLimitInfo struct {
	PerProcessUserTimeLimit int64
	PerJobUserTimeLimit     int64
	LimitFlags              uint32
	MinimumWorkingSetSize   uintptr
	MaximumWorkingSetSize   uintptr
	ActiveProcessLimit      uint32
	Affinity                uintptr
	PriorityClass           uint32
	SchedulingClass         uint32
}

type jobObjectExtendedLimitInfo struct {
	BasicLimitInformation jobObjectBasicLimitInfo
	IoInfo                ioCounters
	ProcessMemoryLimit    uintptr
	JobMemoryLimit        uintptr
	PeakProcessMemoryUsed uintptr
	PeakJobMemoryUsed     uintptr
}

type procTree struct {
	mu  sync.Mutex
	job syscall.Handle
}

func configureProcessGroup(cmd *exec.Cmd) {
	cmd.SysProcAttr = &syscall.SysProcAttr{CreationFlags: syscall.CREATE_NEW_PROCESS_GROUP}
}

func attachProcessTree(cmd *exec.Cmd) procTree {
	if cmd == nil || cmd.Process == nil {
		return procTree{}
	}
	jobHandle, _, _ := procCreateJobObjectW.Call(0, 0)
	if jobHandle == 0 {
		return procTree{}
	}
	job := syscall.Handle(jobHandle)

	info := jobObjectExtendedLimitInfo{
		BasicLimitInformation: jobObjectBasicLimitInfo{
			LimitFlags: jobObjectLimitKillOnJobClose,
		},
	}
	ok, _, _ := procSetInfoJobObject.Call(
		uintptr(job),
		jobObjectExtendedLimitInformation,
		uintptr(unsafe.Pointer(&info)),
		unsafe.Sizeof(info),
	)
	if ok == 0 {
		_ = syscall.CloseHandle(job)
		return procTree{}
	}

	procHandle, _, _ := procOpenProcess.Call(
		processSetQuota|processTerminate,
		0,
		uintptr(uint32(cmd.Process.Pid)),
	)
	if procHandle == 0 {
		_ = syscall.CloseHandle(job)
		return procTree{}
	}
	defer syscall.CloseHandle(syscall.Handle(procHandle))

	assigned, _, _ := procAssignProcessToJob.Call(uintptr(job), procHandle)
	if assigned == 0 {
		_ = syscall.CloseHandle(job)
		return procTree{}
	}
	return procTree{job: job}
}

func (p *procTree) kill(cmd *exec.Cmd) {
	p.mu.Lock()
	job := p.job
	p.mu.Unlock()
	if job != 0 {
		_, _, _ = procTerminateJobObject.Call(uintptr(job), 1)
	}
	if cmd != nil && cmd.Process != nil {
		_ = cmd.Process.Kill()
	}
}

func (p *procTree) close() {
	p.mu.Lock()
	job := p.job
	p.job = 0
	p.mu.Unlock()
	if job != 0 {
		_ = syscall.CloseHandle(job)
	}
}
