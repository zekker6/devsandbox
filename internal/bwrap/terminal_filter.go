package bwrap

import (
	"encoding/binary"
	"errors"
	"fmt"
	"os/exec"
	"runtime"
)

// The bwrap workload keeps the host terminal as its controlling terminal, so
// that job control works. Two ioctl requests would let it put input into that
// terminal, which the host shell then runs: TIOCSTI on any terminal, and
// TIOCLINUX (paste the selection) on a Linux console. bwrap's own answer,
// --new-session, takes job control away, so a seccomp filter refuses the two
// requests and nothing else.

// Values from linux/filter.h, linux/seccomp.h, linux/audit.h and
// asm-generic/ioctls.h. This file builds for darwin too, so it cannot take
// them from golang.org/x/sys/unix; the Linux test compares them with it.
const (
	bpfLoadWord = 0x20 // BPF_LD | BPF_W | BPF_ABS
	bpfAnd      = 0x54 // BPF_ALU | BPF_AND | BPF_K
	bpfJumpEq   = 0x15 // BPF_JMP | BPF_JEQ | BPF_K
	bpfReturn   = 0x06 // BPF_RET | BPF_K

	seccompAllow = 0x7fff0000 // SECCOMP_RET_ALLOW
	seccompErrno = 0x00050000 // SECCOMP_RET_ERRNO
	errnoEPERM   = 1
	errnoENOSYS  = 38

	// Offsets in struct seccomp_data. dataArg1 is the low word of args[1] on a
	// little-endian machine, which both supported architectures are. The
	// kernel reads the ioctl request as 32 bits, so the high word must not
	// take part in the compare: a filter that compared all 64 bits was passed
	// with a request that had a nonzero high word.
	dataNr   = 0
	dataArch = 4
	dataArg1 = 24

	tiocsti   = 0x5412
	tioclinux = 0x541c

	auditArchX8664   = 0xc000003e
	auditArchI386    = 0x40000003
	auditArchAArch64 = 0xc00000b7
	auditArchARM     = 0x40000028

	// x32SyscallBit marks an x32 call. Such a call arrives under
	// auditArchX8664, so a compare of the bare number does not see it.
	x32SyscallBit = 0x40000000
)

// syscallABI is one way a process on a kernel can make system calls.
type syscallABI struct {
	arch   uint32   // the AUDIT_ARCH_* value in seccomp_data.arch
	mask   uint32   // bits cleared from the call number before the compare
	ioctls []uint32 // the numbers of ioctl
}

// filterABIs lists, by GOARCH, every ABI the kernel of that architecture
// accepts. A call from an ABI that is not listed gets ENOSYS: the kernel has
// none, and a filter that let an unknown ABI through would check nothing on it.
var filterABIs = map[string][]syscallABI{
	"amd64": {
		{arch: auditArchX8664, mask: x32SyscallBit, ioctls: []uint32{16, 514}},
		{arch: auditArchI386, ioctls: []uint32{54}},
	},
	"arm64": {
		{arch: auditArchAArch64, ioctls: []uint32{29}},
		{arch: auditArchARM, ioctls: []uint32{54}},
	},
}

type sockFilter struct {
	code   uint16
	jt, jf uint8
	k      uint32
}

// terminalFilter returns the seccomp program for a kernel of goarch, in the
// form bwrap's --seccomp reads: an array of struct sock_filter.
func terminalFilter(goarch string) ([]byte, error) {
	abis, ok := filterABIs[goarch]
	if !ok {
		return nil, fmt.Errorf("no terminal input filter for linux/%s: the bwrap backend cannot protect the terminal on this architecture", goarch)
	}

	// Load the ABI and jump to its block. A compare that matches jumps over
	// the compares and the refusal that follow it, and over the earlier blocks.
	prog := []sockFilter{{code: bpfLoadWord, k: dataArch}}
	var blocks []sockFilter
	for i, abi := range abis {
		prog = append(prog, sockFilter{code: bpfJumpEq, jt: uint8(len(abis) - i + len(blocks)), k: abi.arch})
		blocks = append(blocks, abiBlock(abi)...)
	}
	prog = append(prog, sockFilter{code: bpfReturn, k: seccompErrno | errnoENOSYS})
	prog = append(prog, blocks...)

	out := make([]byte, 0, 8*len(prog))
	for _, ins := range prog {
		out = binary.LittleEndian.AppendUint16(out, ins.code)
		out = append(out, ins.jt, ins.jf)
		out = binary.LittleEndian.AppendUint32(out, ins.k)
	}
	return out, nil
}

// abiBlock allows every call of one ABI except an ioctl with a refused
// request, which gets EPERM.
func abiBlock(abi syscallABI) []sockFilter {
	refused := []uint32{tiocsti, tioclinux}

	block := []sockFilter{{code: bpfLoadWord, k: dataNr}}
	if abi.mask != 0 {
		block = append(block, sockFilter{code: bpfAnd, k: ^abi.mask})
	}
	for i, nr := range abi.ioctls {
		block = append(block, sockFilter{code: bpfJumpEq, jt: uint8(len(abi.ioctls) - i), k: nr})
	}
	block = append(block,
		sockFilter{code: bpfReturn, k: seccompAllow},
		sockFilter{code: bpfLoadWord, k: dataArg1})
	for i, request := range refused {
		block = append(block, sockFilter{code: bpfJumpEq, jt: uint8(len(refused) - i), k: request})
	}
	return append(block,
		sockFilter{code: bpfReturn, k: seccompAllow},
		sockFilter{code: bpfReturn, k: seccompErrno | errnoEPERM})
}

// filterFD is the descriptor the wrapper opens the terminal filter on and
// names in bwrap's --seccomp.
const filterFD = "4"

// filterPrologue is prepended to every script that execs bwrap. It opens the
// filter file, which is the wrapper's first argument, and drops that argument.
const filterPrologue = `[ -r "$1" ] || { echo "devsandbox: cannot read the terminal filter file $1" >&2; exit 1; }
exec 4<"$1"
shift
`

// launchFiles are the files that the wrapper shell opens for bwrap. The shell
// opens them by path because a descriptor cannot be passed down: pasta closes
// every inherited descriptor but the standard three at startup.
type launchFiles struct {
	// filter holds the program from terminalFilter. Every launch has one.
	filter string
	// secretArgs is the file from writeSecretArgs, or empty when no argument
	// is private.
	secretArgs string
}

// writeLaunchFiles writes the files of one launch. secretArgs can be empty.
func writeLaunchFiles(secretArgs []string) (launchFiles, error) {
	prog, err := terminalFilter(runtime.GOARCH)
	if err != nil {
		return launchFiles{}, err
	}
	var files launchFiles
	if files.filter, err = writePrivateFile(prog); err != nil {
		return launchFiles{}, err
	}
	if len(secretArgs) > 0 {
		if files.secretArgs, err = writeSecretArgs(secretArgs); err != nil {
			files.remove()
			return launchFiles{}, err
		}
	}
	return files, nil
}

// remove unlinks the files. The wrapper unlinks secretArgs itself once it is
// open; this covers the filter, and a wrapper that died before that line.
func (f launchFiles) remove() {
	removePrivateFile(f.filter)
	removePrivateFile(f.secretArgs)
}

// wrap puts the prologues that open the files in front of script. It returns
// the new script, the arguments that the prologues consume ahead of the bwrap
// path, and the bwrap options that name the descriptors. --args comes last so
// that the private entries apply after every other option.
func (f launchFiles) wrap(script string) (wrapped string, positional, bwrapOpts []string, err error) {
	if f.filter == "" {
		return "", nil, nil, errors.New("no terminal filter file: a sandbox must not start without it")
	}
	wrapped = filterPrologue
	positional = []string{f.filter}
	bwrapOpts = []string{"--seccomp", filterFD}
	if f.secretArgs != "" {
		rmPath, err := resolveSecretArgsRM(exec.LookPath)
		if err != nil {
			return "", nil, nil, err
		}
		wrapped += secretArgsPrologue
		positional = append(positional, f.secretArgs, rmPath)
		bwrapOpts = append(bwrapOpts, "--args", secretArgsFD)
	}
	return wrapped + script, positional, bwrapOpts, nil
}
