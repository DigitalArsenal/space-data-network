//go:build darwin && cgo

package fsmeta

// interpose_darwin.c is part of this package on darwin and installs the
// libc interpose from a constructor. It is not included here: the go tool
// compiles the .c file once.
