//go:build moejs_jit && windows && (amd64 || arm64)

package execmem

import (
	"sync"
	"syscall"
	"unsafe"
)

var (
	kernel32                  = syscall.NewLazyDLL("kernel32.dll")
	procVirtualAlloc          = kernel32.NewProc("VirtualAlloc")
	procVirtualProtect        = kernel32.NewProc("VirtualProtect")
	procVirtualFree           = kernel32.NewProc("VirtualFree")
	procFlushInstructionCache = kernel32.NewProc("FlushInstructionCache")
	procGetSystemInfo         = kernel32.NewProc("GetSystemInfo")
	procGetCurrentProcess     = kernel32.NewProc("GetCurrentProcess")
)

const (
	memCommit        = 0x1000
	memReserve       = 0x2000
	memRelease       = 0x8000
	pageReadWrite    = 0x04
	pageExecuteRead  = 0x20
	allocGranularity = 64 << 10
)

var loadOnce sync.Once
var loadErr error

func backendErr() error {
	loadOnce.Do(func() {
		for _, p := range []*syscall.LazyProc{procVirtualAlloc, procVirtualProtect, procVirtualFree,
			procFlushInstructionCache, procGetSystemInfo, procGetCurrentProcess} {
			if err := p.Find(); err != nil {
				loadErr = &unavailable{"kernel32", err}
				return
			}
		}
	})
	return loadErr
}

// systemInfo mirrors SYSTEM_INFO.
type systemInfo struct {
	processorArchitecture     uint16
	reserved                  uint16
	pageSize                  uint32
	minimumApplicationAddress uintptr
	maximumApplicationAddress uintptr
	activeProcessorMask       uintptr
	numberOfProcessors        uint32
	processorType             uint32
	allocationGranularity     uint32
	processorLevel            uint16
	processorRevision         uint16
}

var pageOnce sync.Once
var pageSz = 4096

// pageSize returns the allocation unit used for blocks. VirtualAlloc
// reserves address space in 64 KiB units, so smaller blocks waste address
// space but not memory; the page size is what is committed and counted.
func pageSize() int {
	pageOnce.Do(func() {
		var si systemInfo
		procGetSystemInfo.Call(uintptr(unsafe.Pointer(&si)))
		if si.pageSize >= 4096 && si.pageSize&(si.pageSize-1) == 0 {
			pageSz = int(si.pageSize)
		}
	})
	return pageSz
}

func mapRW(size int) ([]byte, error) {
	addr, _, err := procVirtualAlloc.Call(0, uintptr(size), memCommit|memReserve, pageReadWrite)
	if addr == 0 {
		return nil, &unavailable{"VirtualAlloc", err}
	}
	// The memory is outside the Go heap, so the uintptr-to-pointer
	// conversion is sound; going through a pointer to addr keeps vet's
	// unsafeptr check quiet.
	p := *(*unsafe.Pointer)(unsafe.Pointer(&addr))
	return unsafe.Slice((*byte)(p), size), nil
}

func protectRX(mem []byte) error {
	var old uint32
	r, _, err := procVirtualProtect.Call(uintptr(unsafe.Pointer(&mem[0])), uintptr(len(mem)), pageExecuteRead, uintptr(unsafe.Pointer(&old)))
	if r == 0 {
		return &unavailable{"VirtualProtect", err}
	}
	return nil
}

func unmap(mem []byte) error {
	r, _, err := procVirtualFree.Call(uintptr(unsafe.Pointer(&mem[0])), 0, memRelease)
	if r == 0 {
		return err
	}
	return nil
}

func flushICache(addr uintptr, n int) {
	proc, _, _ := procGetCurrentProcess.Call()
	procFlushInstructionCache.Call(proc, addr, uintptr(n))
}
