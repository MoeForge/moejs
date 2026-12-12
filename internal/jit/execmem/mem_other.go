//go:build !moejs_jit || !((linux || darwin || freebsd || windows) && (amd64 || arm64))

package execmem

import "errors"

var errNoBackend = &unavailable{"init", errors.New("no executable memory backend for this platform")}

func backendErr() error { return errNoBackend }

func pageSize() int { return 4096 }

func mapRW(int) ([]byte, error) { return nil, errNoBackend }

func protectRX([]byte) error { return errNoBackend }

func unmap([]byte) error { return errNoBackend }

func flushICache(uintptr, int) {}
