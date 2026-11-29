package openshell

import (
	"bufio"
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"net/url"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"time"

	v1 "github.com/ai-openshell/sdk-go/openshell/v1"

	"github.com/agent-fox-dev/parley/internal/sandbox/runtime"
)

// Logs returns the main process's output, which the gate appends to files
// of the sandbox directory (processLog), the policy log, which is the
// decisions among the log lines the gateway keeps of the sandbox
// (policyLog), or both. A followed log cannot be cut to its last entries:
// Follow with Tail is unsupported.
func (c *client) Logs(ctx context.Context, sandbox string, q runtime.LogQuery) (runtime.LogStream, error) {
	if q.Follow && q.Tail > 0 {
		return nil, c.reach.Observe(unsupported(runtime.OpLogs, "a followed log cannot be cut to its last entries"))
	}
	sb, err := call(c, ctx, runtime.OpLogs, func(ctx context.Context) (*v1.Sandbox, error) {
		return c.sdk.Sandboxes().Get(ctx, c.ws, runtimeName(sandbox))
	})
	if err != nil {
		return nil, err
	}
	var readers []logReader
	if q.Source != runtime.SourcePolicy {
		_, gated := gatedCommand(sb.Spec.Command)
		readers = append(readers, func(ctx context.Context, emit func(runtime.LogEntry) bool) error {
			return c.processLog(ctx, sandbox, gated, q, emit)
		})
	}
	if q.Source != runtime.SourceProcess {
		readers = append(readers, func(ctx context.Context, emit func(runtime.LogEntry) bool) error {
			return c.policyLog(ctx, sandbox, q, emit)
		})
	}
	ctx, cancel := context.WithCancel(ctx)
	s := &logStream{cancel: cancel, entries: make(chan runtime.LogEntry)}
	emit := func(e runtime.LogEntry) bool {
		select {
		case s.entries <- e:
			return true
		case <-ctx.Done():
			return false
		}
	}
	var wg sync.WaitGroup
	var once sync.Once
	for _, read := range readers {
		wg.Go(func() {
			err := read(ctx, emit)
			// A reader that fails ends the stream with its error, and so
			// does the end of a followed log; a log that is read to its
			// end leaves the other to be read to its own.
			if err == nil && !q.Follow {
				return
			}
			once.Do(func() {
				if err != nil {
					s.err = c.streamError(ctx, runtime.OpLogs, err)
				}
				cancel()
			})
		})
	}
	go func() {
		wg.Wait()
		cancel()
		close(s.entries)
	}()
	return s, nil
}

// logReader reads a log and hands every entry to emit, until the log ends,
// the context ends or emit returns false.
type logReader func(ctx context.Context, emit func(runtime.LogEntry) bool) error

// logStream delivers what its readers emit.
type logStream struct {
	cancel  context.CancelFunc
	entries chan runtime.LogEntry
	// err is what the stream ended with besides io.EOF; it is set before
	// entries is closed.
	err error
}

func (s *logStream) Next() (runtime.LogEntry, error) {
	e, ok := <-s.entries
	if ok {
		return e, nil
	}
	if s.err != nil {
		return runtime.LogEntry{}, s.err
	}
	return runtime.LogEntry{}, io.EOF
}

func (s *logStream) Close() error {
	s.cancel()
	for range s.entries {
	}
	return nil
}

// lastEntries keeps the entries it is given, only the last tail of them
// when tail is above 0, so that a long log cut to its end is not held whole.
type lastEntries struct {
	tail    int
	entries []runtime.LogEntry
	// oldest is where the oldest entry is once entries holds tail of them
	// and each new one takes the place of the oldest.
	oldest int
}

// add keeps e in place of the oldest entry once tail are kept; it takes
// the place of an emit, so it returns true.
func (l *lastEntries) add(e runtime.LogEntry) bool {
	if l.tail <= 0 || len(l.entries) < l.tail {
		l.entries = append(l.entries, e)
		return true
	}
	l.entries[l.oldest] = e
	l.oldest = (l.oldest + 1) % l.tail
	return true
}

// emit hands emit the entries kept, in the order they were added.
func (l *lastEntries) emit(emit func(runtime.LogEntry) bool) {
	for _, part := range [2][]runtime.LogEntry{l.entries[l.oldest:], l.entries[:l.oldest]} {
		for _, e := range part {
			if !emit(e) {
				return
			}
		}
	}
}

// The main process's output.

// readerScript prints what the main process wrote to its two output files
// after the byte offsets $2 (stdout) and $3 (stderr), in the sandbox
// directory $1: for each file that grew, a line "O <time> <bytes>" or
// "E <time> <bytes>" and then that many bytes of it. With $4 set it goes
// on, looking every second, while the file reader names it ($5). Every
// time it prints, it appends "<time> <stdout size> <stderr size>" to the
// index, which is what gives a line the same time whenever it is read
// again.
//
// The gateway does not stop a command whose stream the client closed, so a
// reader that follows ends itself: the next one takes the reader file over.
const readerScript = `d=$1; o=$2; e=$3; follow=$4; id=$5
size() { if [ -f "$1" ]; then s=$(wc -c <"$1"); else s=0; fi; echo "$((s))"; }
send() {
	printf '%s %s %s\n' "$1" "$t" "$(($4-$3))"
	tail -c "+$(($3+1))" "$2" | head -c "$(($4-$3))"
}
mkdir -p "$d" || exit 126
[ -z "$follow" ] || printf '%s\n' "$id" >"$d/` + fileReader + `"
while :; do
	no=$(size "$d/` + fileStdout + `"); ne=$(size "$d/` + fileStderr + `")
	if [ "$no" -gt "$o" ] || [ "$ne" -gt "$e" ]; then
		t=$(date +%s)
		printf '%s %s %s\n' "$t" "$no" "$ne" >>"$d/` + fileIndex + `"
		[ "$no" -le "$o" ] || { send O "$d/` + fileStdout + `" "$o" "$no"; o=$no; }
		[ "$ne" -le "$e" ] || { send E "$d/` + fileStderr + `" "$e" "$ne"; e=$ne; }
	fi
	[ -n "$follow" ] || exit 0
	cur=; read -r cur <"$d/` + fileReader + `" 2>/dev/null
	[ "$cur" = "$id" ] || exit 0
	sleep 1
done`

// The two output files of the main process, as the reader names them.
var tracks = [2]struct {
	tag    string
	stream runtime.OutputStream
}{{"O", runtime.Stdout}, {"E", runtime.Stderr}}

// mark is a line of the index: at time, the output files had these sizes.
type mark struct {
	time int64
	size [2]int64
}

// lineBack is how far before the first byte it wants the reader starts, so
// that a line that began before it is read whole.
const lineBack = 64 << 10

// maxLine is the most bytes of output without a line end that are held
// for the rest of the line.
const maxLine = 1 << 20

// processLog emits the main process's output from q.Since on as lines,
// each with the time the index gives the byte that ends it. A sandbox
// without a gated main process has no output: its log is empty, and a
// followed one stays open until the context ends.
func (c *client) processLog(ctx context.Context, sandbox string, gated bool, q runtime.LogQuery, emit func(runtime.LogEntry) bool) error {
	if !gated {
		if q.Follow {
			<-ctx.Done()
		}
		return nil
	}
	name := runtimeName(sandbox)
	// The index as it is now: no index yet is no output read yet.
	var index []mark
	if r, err := c.sdk.Exec().Run(ctx, c.ws, name, []string{"cat", c.dir + "/" + fileIndex}, plainExec); err != nil {
		return err
	} else if r.ExitCode == 0 {
		index = parseIndex(r.Stdout)
	}
	var since int64
	if !q.Since.IsZero() {
		since = q.Since.Unix()
	}
	lines := &outputLines{index: index}
	for _, m := range index {
		if m.time < since {
			lines.start = m.size
		}
	}
	for i := range lines.pos {
		lines.pos[i] = max(0, lines.start[i]-lineBack)
	}
	follow := ""
	if q.Follow {
		follow = "1"
	}
	s, err := c.sdk.Exec().Stream(ctx, c.ws, name, []string{"sh", "-c", readerScript, "parley-logs", c.dir,
		strconv.FormatInt(lines.pos[0], 10), strconv.FormatInt(lines.pos[1], 10), follow, randomID()}, plainExec)
	if err != nil {
		return err
	}
	defer s.Close()
	in := bufio.NewReader(&output{c: c, ctx: ctx, op: runtime.OpLogs, s: s, endsWhenClosed: true})
	kept := &lastEntries{tail: q.Tail}
	take := emit
	if !q.Follow {
		take = kept.add
	}
	for {
		head, err := in.ReadString('\n')
		if err == io.EOF && head == "" {
			break
		}
		if err != nil {
			return err
		}
		var tag string
		var at, n int64
		if _, err := fmt.Sscanf(head, "%s %d %d\n", &tag, &at, &n); err != nil || n < 0 {
			return fmt.Errorf("the log reader printed %q, which is no header", head)
		}
		track := 0
		if tag == tracks[1].tag {
			track = 1
		}
		data := make([]byte, n)
		if _, err := io.ReadFull(in, data); err != nil {
			return err
		}
		if !lines.add(track, at, data, take) {
			return nil
		}
	}
	if !q.Follow {
		lines.flush(take)
		kept.emit(emit)
	}
	return nil
}

func parseIndex(raw []byte) []mark {
	var index []mark
	for line := range strings.Lines(string(raw)) {
		var m mark
		if _, err := fmt.Sscanf(line, "%d %d %d", &m.time, &m.size[0], &m.size[1]); err == nil {
			index = append(index, m)
		}
	}
	return index
}

// outputLines cuts the output the reader prints into lines.
type outputLines struct {
	// index is the index as it was before the reader started: a byte it
	// covers has the time of the first mark that reaches it, and a byte
	// after it the time the reader printed it with. Readers that run at
	// once append to it in no set order, so its sizes need not grow.
	index []mark
	// next is, for each file, the first mark that may still reach the end
	// of a line: each mark before it is short of an offset already passed,
	// and as the offsets only grow, it can reach no later line's end.
	next [2]int
	// start is the offset of each file from which lines are wanted: a line
	// that ends at or before it is left out.
	start [2]int64
	// pos is the offset of each file after the bytes taken so far, and
	// held the bytes of its last line, which has not ended yet, read at
	// heldAt.
	pos    [2]int64
	held   [2][]byte
	heldAt [2]int64
}

// add takes data, read from a file at the time at, and emits the lines it
// ends; it returns false once emit does.
func (l *outputLines) add(track int, at int64, data []byte, emit func(runtime.LogEntry) bool) bool {
	for len(data) > 0 {
		i := bytes.IndexByte(data, '\n')
		if i < 0 {
			l.held[track] = append(l.held[track], data...)
			l.heldAt[track] = at
			l.pos[track] += int64(len(data))
			if len(l.held[track]) > maxLine {
				return l.end(track, emit)
			}
			return true
		}
		l.held[track] = append(l.held[track], data[:i]...)
		l.heldAt[track] = at
		l.pos[track] += int64(i) + 1
		data = data[i+1:]
		if !l.end(track, emit) {
			return false
		}
	}
	return true
}

// end emits the held bytes of a file as a line, unless it ends before the
// offset lines are wanted from.
func (l *outputLines) end(track int, emit func(runtime.LogEntry) bool) bool {
	text := string(l.held[track])
	l.held[track] = l.held[track][:0]
	if l.pos[track] <= l.start[track] {
		return true
	}
	at := l.heldAt[track]
	for l.next[track] < len(l.index) && l.index[l.next[track]].size[track] < l.pos[track] {
		l.next[track]++
	}
	if l.next[track] < len(l.index) {
		at = l.index[l.next[track]].time
	}
	return emit(runtime.LogEntry{Time: time.Unix(at, 0).UTC(), Source: runtime.SourceProcess, Stream: tracks[track].stream, Text: text})
}

// flush emits the last line of each file when it has no line end.
func (l *outputLines) flush(emit func(runtime.LogEntry) bool) {
	for track := range l.held {
		if len(l.held[track]) > 0 && !l.end(track, emit) {
			return
		}
	}
}

// The policy log.

// logSource is the source of the log lines a sandbox's supervisor writes,
// its policy decisions among them, and policyBacklog how many of the lines
// already written a read of the policy log asks the gateway for.
const (
	logSource     = "sandbox"
	policyBacklog = 10000
)

// policyLog emits the policy decisions among the log lines the gateway
// keeps of the sandbox, from q.Since on: the lines it holds already, and
// with q.Follow those that follow, until the context ends.
func (c *client) policyLog(ctx context.Context, sandbox string, q runtime.LogQuery, emit func(runtime.LogEntry) bool) error {
	name := runtimeName(sandbox)
	wanted := func(l *v1.LogLine) (runtime.LogEntry, bool) {
		if l == nil || l.Source != logSource || l.Timestamp.Before(q.Since) {
			return runtime.LogEntry{}, false
		}
		return policyEntry(l.Timestamp, l.Message)
	}
	if !q.Follow {
		opts := []v1.LogOption{v1.WithLogSources(logSource), v1.WithLogLines(policyBacklog)}
		if !q.Since.IsZero() {
			opts = append(opts, v1.WithLogSince(q.Since))
		}
		res, err := c.sdk.Sandboxes().GetLogs(ctx, c.ws, name, opts...)
		if err != nil {
			return err
		}
		kept := &lastEntries{tail: q.Tail}
		for i := range res.Lines {
			if e, ok := wanted(&res.Lines[i]); ok {
				kept.add(e)
			}
		}
		kept.emit(emit)
		return nil
	}
	w, err := c.sdk.SandboxLogsWatch().WatchLogs(ctx, c.ws, name, v1.WatchLogsOptions{
		FollowLogs: true, LogSources: []string{logSource}, LogTailLines: policyBacklog,
	})
	if err != nil {
		return err
	}
	defer w.Stop()
	for {
		select {
		case <-ctx.Done():
			return nil
		case ev, ok := <-w.ResultChan():
			switch {
			case !ok, ev.Type == v1.EventError && closedByGateway(ev.Err):
				return nil
			case ev.Type == v1.EventError:
				if ev.Err != nil {
					return ev.Err
				}
				return errors.New("the gateway's log stream failed")
			case ev.Object == nil:
				continue
			}
			if e, ok := wanted(ev.Object.Log); ok && !emit(e) {
				return nil
			}
		}
	}
}

// closedByGateway reports whether err is the gateway's cancellation of a
// stream, which is how it ends the streams of a sandbox that stops or is
// deleted: the end of that sandbox's log, not a failure to read it.
func closedByGateway(err error) bool {
	var se *v1.StatusError
	return errors.As(err, &se) && se.Code == v1.ErrorCancelled
}

// A policy decision as the sandbox's supervisor logs it, for a connection:
//
//	NET:OPEN [MED] DENIED /usr/bin/curl(0) -> example.com:443 [reason:...]
//
// and for a request on an inspected connection:
//
//	HTTP:GET [INFO] ALLOWED GET http://example.com/x [policy:... engine:l7]
var (
	connectionDecision = regexp.MustCompile(`^NET:OPEN \[[A-Z]+\] (ALLOWED|DENIED) (.+?)(?:\(\d+\))? -> (\S+)(?: \[.*)?$`)
	requestDecision    = regexp.MustCompile(`^HTTP:[A-Z]+ \[[A-Z]+\] (ALLOWED|DENIED) ([A-Z]+) (\S+)(?: \[.*)?$`)
)

// policyEntry is the policy log's entry of a log line of the sandbox's
// supervisor, written at the time at, and whether the line is a decision
// at all.
func policyEntry(at time.Time, line string) (runtime.LogEntry, bool) {
	e := runtime.LogEntry{Time: at, Source: runtime.SourcePolicy, Text: line}
	action := func(word string) string {
		if word == "ALLOWED" {
			return "allow"
		}
		return "deny"
	}
	if m := connectionDecision.FindStringSubmatch(line); m != nil {
		host, port, err := net.SplitHostPort(m[3])
		if err != nil {
			return e, false
		}
		e.Action, e.Program, e.Host = action(m[1]), m[2], host
		e.Port, _ = strconv.Atoi(port)
		return e, true
	}
	if m := requestDecision.FindStringSubmatch(line); m != nil {
		u, err := url.Parse(m[3])
		if err != nil || u.Host == "" {
			return e, false
		}
		e.Action, e.Method, e.Host, e.Path = action(m[1]), m[2], u.Hostname(), u.EscapedPath()
		switch port := u.Port(); {
		case port != "":
			e.Port, _ = strconv.Atoi(port)
		case u.Scheme == "https":
			e.Port = 443
		default:
			e.Port = 80
		}
		return e, true
	}
	return e, false
}
