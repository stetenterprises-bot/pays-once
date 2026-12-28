package main

import (
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"syscall"
	"time"
)

// machineSlot limits the histories of all runs on this computer together. An overloaded computer makes every program
// look slow, and a test that depends on time must not be the cause of that. The lock goes away with the process.
//
// "lane" lets one history of each run through without a lock, so that a small run is not starved by large ones.
func machineSlot(lane chan struct{}) (release func()) {
	dir := filepath.Join(os.TempDir(), fmt.Sprintf("pays-once-slots-%d", os.Getuid()))
	if os.MkdirAll(dir, 0o700) != nil {
		return func() {}
	}
	n := 4 * runtime.NumCPU()
	for i := os.Getpid(); ; i++ {
		select {
		case lane <- struct{}{}:
			return func() { <-lane }
		default:
		}
		f, err := os.OpenFile(filepath.Join(dir, fmt.Sprint(i%n)), os.O_CREATE|os.O_RDWR|syscall.O_CLOEXEC, 0o600)
		if err != nil {
			return func() {}
		}
		if syscall.Flock(int(f.Fd()), syscall.LOCK_EX|syscall.LOCK_NB) == nil {
			return func() { f.Close() }
		}
		f.Close()
		if i%n == 0 {
			time.Sleep(25 * time.Millisecond)
		}
	}
}
