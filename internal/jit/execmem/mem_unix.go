//go:build moejs_jit && (linux || darwin || freebsd) && (amd64 || arm64)

package execmem

import (
	"os"
	"syscall"
)

func backendErr() error { return nil }

func pageSize() int { return os.Getpagesize() }

func mapRW(size int) ([]byte, error) {
	mem, err := syscall.Mmap(-1, 0, size, syscall.PROT_READ|syscall.PROT_WRITE, syscall.MAP_PRIVATE|syscall.MAP_ANON)
	if err != nil {
		return nil, &unavailable{"mmap", err}
	}
	return mem, nil
}

func protectRX(mem []byte) error {
	if err := mprotect(mem, syscall.PROT_READ|syscall.PROT_EXEC); err != nil {
		return &unavailable{"mprotect", err}
	}
	return nil
}

func unmap(mem []byte) error { return syscall.Munmap(mem) }
