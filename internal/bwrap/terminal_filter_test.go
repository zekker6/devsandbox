package bwrap

import (
	"encoding/binary"
	"testing"
)

// runFilter interprets a program from terminalFilter over one system call, the
// way the kernel does, and returns the action. It knows only the four
// instructions the generator emits; the Linux test gives the same bytes to the
// kernel.
func runFilter(t *testing.T, prog []byte, arch, nr uint32, arg1 uint64) uint32 {
	t.Helper()
	if len(prog) == 0 || len(prog)%8 != 0 {
		t.Fatalf("program length %d is not a positive multiple of 8", len(prog))
	}
	data := make([]byte, 64) // struct seccomp_data
	binary.LittleEndian.PutUint32(data[0:], nr)
	binary.LittleEndian.PutUint32(data[4:], arch)
	binary.LittleEndian.PutUint64(data[24:], arg1)

	var acc uint32
	for pc := 0; pc < len(prog)/8; pc++ {
		ins := prog[8*pc:]
		code, jt, jf, k := binary.LittleEndian.Uint16(ins), ins[2], ins[3], binary.LittleEndian.Uint32(ins[4:])
		switch code {
		case bpfLoadWord:
			acc = binary.LittleEndian.Uint32(data[k:])
		case bpfAnd:
			acc &= k
		case bpfJumpEq:
			if acc == k {
				pc += int(jt)
			} else {
				pc += int(jf)
			}
		case bpfReturn:
			return k
		default:
			t.Fatalf("instruction %d has unknown code %#x", pc, code)
		}
	}
	t.Fatal("program ended without a return")
	return 0
}

func TestTerminalFilter(t *testing.T) {
	const (
		allow  = seccompAllow
		refuse = seccompErrno | errnoEPERM
		noABI  = seccompErrno | errnoENOSYS
		tcgets = 0x5401
	)
	for _, tc := range []struct {
		name   string
		goarch string
		arch   uint32
		nr     uint32
		arg1   uint64
		want   uint32
	}{
		{"amd64 TIOCSTI", "amd64", auditArchX8664, 16, tiocsti, refuse},
		{"amd64 TIOCLINUX", "amd64", auditArchX8664, 16, tioclinux, refuse},
		{"amd64 TIOCSTI with a high word", "amd64", auditArchX8664, 16, 0xdead_0000_0000 | tiocsti, refuse},
		{"amd64 other ioctl", "amd64", auditArchX8664, 16, tcgets, allow},
		{"amd64 other call with the same argument", "amd64", auditArchX8664, 1, tiocsti, allow},
		{"amd64 setsockopt has the i386 ioctl number", "amd64", auditArchX8664, 54, tiocsti, allow},
		{"x32 ioctl", "amd64", auditArchX8664, x32SyscallBit | 514, tiocsti, refuse},
		{"x32 bit on the 64-bit ioctl number", "amd64", auditArchX8664, x32SyscallBit | 16, tioclinux, refuse},
		{"x32 other ioctl", "amd64", auditArchX8664, x32SyscallBit | 514, tcgets, allow},
		{"i386 TIOCSTI", "amd64", auditArchI386, 54, tiocsti, refuse},
		{"i386 TIOCLINUX", "amd64", auditArchI386, 54, tioclinux, refuse},
		{"i386 other ioctl", "amd64", auditArchI386, 54, tcgets, allow},
		{"i386 lchown has the 64-bit ioctl number", "amd64", auditArchI386, 16, tiocsti, allow},
		{"amd64 kernel, unknown ABI", "amd64", auditArchAArch64, 29, tcgets, noABI},
		{"arm64 TIOCSTI", "arm64", auditArchAArch64, 29, tiocsti, refuse},
		{"arm64 TIOCLINUX with a high word", "arm64", auditArchAArch64, 29, 1<<32 | tioclinux, refuse},
		{"arm64 other ioctl", "arm64", auditArchAArch64, 29, tcgets, allow},
		{"arm64 other call", "arm64", auditArchAArch64, 16, tiocsti, allow},
		{"arm TIOCSTI", "arm64", auditArchARM, 54, tiocsti, refuse},
		{"arm other ioctl", "arm64", auditArchARM, 54, tcgets, allow},
		{"arm64 kernel, unknown ABI", "arm64", auditArchX8664, 16, tcgets, noABI},
	} {
		t.Run(tc.name, func(t *testing.T) {
			prog, err := terminalFilter(tc.goarch)
			if err != nil {
				t.Fatal(err)
			}
			if got := runFilter(t, prog, tc.arch, tc.nr, tc.arg1); got != tc.want {
				t.Errorf("action = %#x, want %#x", got, tc.want)
			}
		})
	}
}

// An architecture without a table must stop the launch: a sandbox that starts
// without the filter shares the terminal with nothing in front of it.
func TestTerminalFilter_UnknownArchitecture(t *testing.T) {
	if prog, err := terminalFilter("riscv64"); err == nil {
		t.Errorf("terminalFilter(riscv64) = %d bytes, want an error", len(prog))
	}
	if _, _, _, err := (launchFiles{}).wrap(`exec "$@"`); err == nil {
		t.Error("wrap() without a filter file succeeded, want a refusal")
	}
}
