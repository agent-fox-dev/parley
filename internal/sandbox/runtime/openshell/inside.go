package openshell

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/hex"
	"fmt"
	"io"
	"io/fs"
	"path"
	"slices"
	"strconv"
	"strings"

	v1 "github.com/ai-openshell/sdk-go/openshell/v1"

	"github.com/agent-fox-dev/parley/internal/sandbox/runtime"
)

// What the SDK has no call for and the gateway can still do, the client does
// with commands it runs inside the sandbox (ADR 13): the main process is
// held behind a gate until RunMain, a file is uploaded as the arguments of
// printf, which is also how a command's input reaches the file the command
// reads, and a file is downloaded by printing it. All of it needs a POSIX
// sh in the image, with printf, cat, tail, head, wc, date, sleep, mkdir,
// chmod and rm; Download alone needs test and cat only.

// DefaultSandboxDir is the directory inside a sandbox where the client
// keeps what it needs there, unless Deps.SandboxDir names another.
const DefaultSandboxDir = "/tmp/.parley"

// The files of the sandbox directory: the gate's release, the main
// process's output by stream, the times its output was read at, and the
// reader that follows it.
const (
	fileRun    = "run"
	fileStdout = "stdout"
	fileStderr = "stderr"
	fileIndex  = "index"
	fileReader = "reader"
)

// gateName is the name the gate's shell runs under, which marks a sandbox's
// command as a gated main process.
const gateName = "parley-main"

// gateScript is the gateway's main process of a sandbox that has a main
// command: it waits in the sandbox directory $1 until RunMain releases it,
// then becomes the command in the working directory $2, with its output
// appended to the files Logs reads. The gateway takes the main process's
// command when it creates the sandbox and starts it at once, before the hub
// has checked the workspace out; the gate is what lets the hub start it
// afterwards. It takes the release away, so that a sandbox the gateway
// starts again waits for RunMain again.
const gateScript = `d=$1; w=$2; shift 2
mkdir -p "$d" || exit 126
until [ -e "$d/` + fileRun + `" ]; do sleep 0.2 2>/dev/null || sleep 1; done
rm -f "$d/` + fileRun + `"
[ -z "$w" ] || cd "$w" || exit 126
exec "$@" >>"$d/` + fileStdout + `" 2>>"$d/` + fileStderr + `"`

// gated is the command of the gate for the main command in workDir.
func (c *client) gated(workDir string, command []string) []string {
	return append([]string{"sh", "-c", gateScript, gateName, c.dir, workDir}, command...)
}

// gatedCommand is the main command behind the gate that the sandbox command
// is, and whether command is a gate at all.
func gatedCommand(command []string) ([]string, bool) {
	if len(command) < 6 || command[2] != gateScript || command[3] != gateName {
		return nil, false
	}
	return command[6:], true
}

// RunMain releases the gate the sandbox was created behind (gateScript). The
// gateway fixes the main process's command at creation, so a sandbox created
// without one, or with another one, cannot be given this one: that is
// unsupported.
func (c *client) RunMain(ctx context.Context, sandbox string, command []string) error {
	return c.do(ctx, runtime.OpRunMain, func(ctx context.Context) error {
		sb, err := c.sdk.Sandboxes().Get(ctx, c.ws, runtimeName(sandbox))
		if err != nil {
			return err
		}
		main, ok := gatedCommand(sb.Spec.Command)
		switch {
		case !ok:
			return unsupported(runtime.OpRunMain, "the sandbox was created without a main process, and the gateway takes its command at creation only")
		case !slices.Equal(main, command):
			return unsupported(runtime.OpRunMain, "the sandbox was created with another main process, and the gateway takes its command at creation only")
		}
		return c.inside(ctx, runtime.OpRunMain, sandbox, "release the main process",
			[]string{"sh", "-c", `mkdir -p "$0" && : >"$0/` + fileRun + `"`, c.dir})
	})
}

// inside runs a command of the client's own in the sandbox and fails, as
// unavailable, unless it exits 0: what names the step in the error.
func (c *client) inside(ctx context.Context, op, sandbox, what string, command []string) error {
	r, err := c.sdk.Exec().Run(ctx, c.ws, runtimeName(sandbox), command, plainExec)
	if err != nil {
		return err
	}
	if r.ExitCode != 0 {
		return runtime.NewError(runtime.ErrUnavailable, op,
			fmt.Sprintf("%s in the sandbox: exit code %d: %s", what, r.ExitCode, strings.TrimSpace(string(r.Stderr))))
	}
	return nil
}

// maxArgument is the most bytes of one argument the client sends, and
// maxWrite the most bytes of a file one command writes: the gateway refuses
// an argument over 32,768 bytes and a command over 262,144, and a byte takes
// up to four bytes of a printf format.
const (
	maxArgument = 30000
	maxWrite    = 48 << 10
)

// printfChunks is data as printf formats of at most maxArgument bytes each
// that print it byte for byte: letters, digits and a few signs as they
// are, every other byte as its octal escape, so that a format is valid
// UTF-8 without a NUL, as the gateway takes an argument, and holds no
// conversion.
func printfChunks(data []byte) []string {
	var chunks []string
	var b strings.Builder
	for _, ch := range data {
		if b.Len() > maxArgument-4 {
			chunks = append(chunks, b.String())
			b.Reset()
		}
		if ch >= '0' && ch <= '9' || ch >= 'a' && ch <= 'z' || ch >= 'A' && ch <= 'Z' || strings.IndexByte(" _.,:/=+@", ch) >= 0 {
			b.WriteByte(ch)
		} else {
			fmt.Fprintf(&b, `\%03o`, ch)
		}
	}
	if b.Len() > 0 {
		chunks = append(chunks, b.String())
	}
	return chunks
}

// writeFile writes what r holds to a file of the sandbox, which it creates
// with its parent directories or empties. The SDK's run takes no input and
// its file transfer has no transport, so the bytes travel as arguments of
// printf, at most maxWrite of them a command.
func (c *client) writeFile(ctx context.Context, op, sandbox, file string, r io.Reader) error {
	if err := c.inside(ctx, op, sandbox, "create the file",
		[]string{"sh", "-c", `mkdir -p "$1" && : >"$0"`, file, path.Dir(file)}); err != nil {
		return err
	}
	buf := make([]byte, maxWrite)
	for {
		n, err := io.ReadFull(r, buf)
		if n > 0 {
			command := append([]string{"sh", "-c", `f=$0; for a; do printf "$a"; done >>"$f"`, file}, printfChunks(buf[:n])...)
			if err := c.inside(ctx, op, sandbox, "write the file", command); err != nil {
				return err
			}
		}
		switch err {
		case nil:
		case io.EOF, io.ErrUnexpectedEOF:
			return nil
		default:
			return err
		}
	}
}

// Upload writes what r holds to a file of the sandbox (writeFile) and gives
// it the mode.
func (c *client) Upload(ctx context.Context, sandbox, file string, mode fs.FileMode, r io.Reader) error {
	err := c.writeFile(ctx, runtime.OpUpload, sandbox, file, r)
	if err == nil {
		err = c.inside(ctx, runtime.OpUpload, sandbox, "set the file's mode",
			[]string{"chmod", strconv.FormatUint(uint64(mode.Perm()), 8), file})
	}
	return c.result(ctx, runtime.OpUpload, err)
}

// plainExec runs a command of the hub's inside the sandbox as it is given,
// with no login shell around it.
var plainExec = v1.ExecOptions{NoLoginShell: true}

// randomID is 16 random hexadecimal digits, which tell apart the files and
// the readers of one sandbox.
func randomID() string {
	var id [8]byte
	_, _ = rand.Read(id[:]) // crypto/rand.Read never fails
	return hex.EncodeToString(id[:])
}

// inputFile writes input to a new file of the sandbox directory and returns
// its path.
func (c *client) inputFile(ctx context.Context, op, sandbox string, input []byte) (string, error) {
	file := path.Join(c.dir, "stdin-"+randomID())
	if err := c.writeFile(ctx, op, sandbox, file, bytes.NewReader(input)); err != nil {
		// The command that would have removed the file never runs.
		_ = c.inside(context.WithoutCancel(ctx), op, sandbox, "remove the input file", []string{"rm", "-f", file})
		return "", err
	}
	return file, nil
}

// withInput is the command that runs command with the file as its standard
// input, and removes the file once it is open.
func withInput(file string, command []string) []string {
	return append([]string{"sh", "-c", `exec <"$0" || exit 126; rm -f "$0"; exec "$@"`, file}, command...)
}

// Download returns a file of the sandbox as cat prints it. A path that is
// not a file is not found.
func (c *client) Download(ctx context.Context, sandbox, file string) (io.ReadCloser, error) {
	err := c.do(ctx, runtime.OpDownload, func(ctx context.Context) error {
		r, err := c.sdk.Exec().Run(ctx, c.ws, runtimeName(sandbox), []string{"test", "-f", file}, plainExec)
		if err != nil {
			return err
		}
		if r.ExitCode != 0 {
			return notFound(runtime.OpDownload, file+" is not a file of the sandbox")
		}
		return nil
	})
	if err != nil {
		return nil, err
	}
	s, err := c.sdk.Exec().Stream(ctx, c.ws, runtimeName(sandbox), []string{"cat", "--", file}, plainExec)
	if err := c.result(ctx, runtime.OpDownload, err); err != nil {
		return nil, err
	}
	return &output{c: c, ctx: ctx, op: runtime.OpDownload, s: s}, nil
}

// output reads the standard output of a command of the client's own. It
// ends with io.EOF only when the command exited 0: a command that failed,
// a stream that broke and a context that ended are errors of kind
// unavailable, so that output cut short is never taken for the whole.
type output struct {
	c   *client
	ctx context.Context
	op  string
	s   v1.ExecStream
	// endsWhenClosed makes a stream the gateway canceled the end of the
	// output, as for a log, which ends with its sandbox.
	endsWhenClosed bool

	buf    []byte
	stderr []byte
	err    error
}

func (o *output) Read(p []byte) (int, error) {
	for len(o.buf) == 0 {
		if o.err != nil {
			return 0, o.err
		}
		ch, err := o.s.Next()
		switch {
		case err == io.EOF:
			o.err = o.end()
		case o.endsWhenClosed && closedByGateway(err):
			o.err = io.EOF
		case err != nil:
			_, reason := classify(o.ctx, err)
			o.err = o.c.reach.Observe(runtime.NewError(runtime.ErrUnavailable, o.op, o.c.scrub.Scrub(reason)))
		case ch.Stream == v1.StreamStderr:
			o.stderr = append(o.stderr, ch.Data[:min(len(ch.Data), 1024-len(o.stderr))]...)
		default:
			o.buf = ch.Data
		}
	}
	n := copy(p, o.buf)
	o.buf = o.buf[n:]
	return n, nil
}

// end is the error the output ends with once its stream has ended.
func (o *output) end() error {
	code, err := o.s.ExitCode()
	reason := ""
	switch {
	case err != nil:
		_, reason = classify(o.ctx, err)
	case code != 0:
		reason = fmt.Sprintf("the command exited %d: %s", code, strings.TrimSpace(string(o.stderr)))
	default:
		return io.EOF
	}
	return runtime.NewError(runtime.ErrUnavailable, o.op, o.c.scrub.Scrub(reason))
}

func (o *output) Close() error { return o.s.Close() }
