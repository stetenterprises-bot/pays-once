package main

import "syscall"

const (
	sysIoUringSetup = 425
	sysGettimeofday = 96
	sysTime         = 201
)

var (
	sysAlways     = []uint32{42, 82, 264, 316, 87, 263, 77, 40, 326, 85} // connect, rename*, unlink*, ftruncate, sendfile, copy_file_range, creat
	sysWrites     = []uint32{1, 18, 20, 296, 328, 44, 46, 307}           // write, pwrite64, writev, pwritev, pwritev2, sendto, sendmsg, sendmmsg
	sysOpens      = map[uint32]int{2: 1, 257: 2}
	sysClockPlain = []uint32{sysGettimeofday, sysTime}
)

type call struct {
	nr   uint64
	a    [6]uint64
	regs syscall.PtraceRegs
}

func readCall(pid int) (c call, ok bool) {
	if syscall.PtraceGetRegs(pid, &c.regs) != nil {
		return c, false
	}
	r := &c.regs
	c.nr, c.a = r.Orig_rax, [6]uint64{r.Rdi, r.Rsi, r.Rdx, r.R10, r.R8, r.R9}
	return c, true
}

func stackPointer(pid int) uintptr {
	var r syscall.PtraceRegs
	_ = syscall.PtraceGetRegs(pid, &r)
	return uintptr(r.Rsp)
}

// answer skips the call and gives it this result.
func (c *call) answer(pid int, addr uintptr, data []byte, ret int64) {
	if addr != 0 {
		_, _ = syscall.PtracePokeData(pid, addr, data)
	}
	c.regs.Orig_rax, c.regs.Rax = ^uint64(0), uint64(ret)
	_ = syscall.PtraceSetRegs(pid, &c.regs)
}

// redirect points an argument at new data below the red zone.
func (c *call) redirect(pid, arg int, data []byte) {
	at := (c.regs.Rsp - 1024) &^ 15
	_, _ = syscall.PtracePokeData(pid, uintptr(at), data)
	if arg == 3 {
		c.regs.R10 = at
	}
	_ = syscall.PtraceSetRegs(pid, &c.regs)
}

func (c *call) kind() (string, [6]uint64) {
	a := c.a
	at := uint64(0xffffffffffffff9c) // AT_FDCWD
	switch c.nr {
	case 42:
		return "connect", a
	case 1, 18:
		return "write", a
	case 20, 296, 328:
		return "writev", a
	case 44:
		return "sendto", a
	case 46, 307:
		return "sendmsg", a
	case 77, 40, 326:
		if c.nr == 326 {
			a[0] = a[2]
		}
		return "truncate-fd", a
	case 2:
		return "open", [6]uint64{at, a[0], a[1]}
	case 85:
		return "open", [6]uint64{at, a[0], syscall.O_CREAT | syscall.O_TRUNC}
	case 257:
		return "open", a
	case 82:
		return "rename", [6]uint64{at, a[0], at, a[1]}
	case 264, 316:
		return "rename", a
	case 87:
		return "delete", [6]uint64{at, a[0]}
	case 263:
		return "delete", a
	}
	return "", a
}
