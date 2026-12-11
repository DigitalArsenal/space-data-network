//go:build !cgo

// Package fsmeta is a no-op without cgo. The darwin interpose that keeps
// directory updates out of the OpenZFS rw_tryupgrade deadlock needs cgo.
package fsmeta
