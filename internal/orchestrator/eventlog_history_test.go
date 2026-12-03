package orchestrator

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/otwarteklatki/swarm-cannon/internal/domain"
	"github.com/otwarteklatki/swarm-cannon/internal/events"
)

// Tests for the run log's history (P9-38): the lifecycle events a rotation
// used to throw away with the segment it replaced. Every helper here is
// prefixed "ehist".

// ehistMaxBytes is a cap a dozen of the scripted events fit under, so a few
// dozen writes roll the log several times.
const ehistMaxBytes = 2048

// ehistWriter writes a deterministic interleaving of lifecycle and agent
// output events — one lifecycle event, then two lines of output — and
// remembers what reached the log.
type ehistWriter struct {
	t   *testing.T
	log *EventLog
	n   int
	// lifecycle and output are the events written, in order. segment[i] is
	// how many times the log had rotated once lifecycle[i] was in it, which
	// is the segment it went into.
	lifecycle []events.Event
	output    []events.Event
	segment   []int
}

// ehistCrash is what a fault hook panics with to stand in for the process
// dying at a step of a rotation.
type ehistCrash struct{ step eventLogStep }

// next builds the writer's next event without writing it.
func (w *ehistWriter) next() events.Event {
	n := w.n
	w.n++
	switch {
	case n%3 != 0:
		return events.AgentOutput{
			Meta: elogAt(n), Agent: "eng-sc-1-r1", Stream: events.StreamStdout,
			Line: fmt.Sprintf("output %04d: a line of the agent's output that is not especially short", n),
		}
	case n%2 == 0:
		return events.Warning{Meta: elogAt(n), Source: SourceGates, Message: fmt.Sprintf("lifecycle %04d", n)}
	default:
		return events.BeadStateChanged{
			Meta: elogAt(n), Bead: domain.BeadID(fmt.Sprintf("sc-%04d", n)),
			From: domain.BeadStateOpen, To: domain.BeadStateInProgress, Round: 1,
		}
	}
}

// writeOne writes the next event and reports whether a fault hook "killed
// the process" during it. An event whose write died is not recorded: the
// rotation runs before the write, so it never reached the log, exactly as
// for a run that was killed there.
func (w *ehistWriter) writeOne() (crashed bool) {
	w.t.Helper()
	ev := w.next()
	defer func() {
		if r := recover(); r != nil {
			if _, ok := r.(ehistCrash); !ok {
				panic(r)
			}
			crashed = true
		}
	}()
	require.NoError(w.t, w.log.Write(ev))
	if ev.Kind() == events.KindAgentOutput {
		w.output = append(w.output, ev)
	} else {
		w.lifecycle = append(w.lifecycle, ev)
		w.segment = append(w.segment, w.log.Rotations())
	}
	return false
}

// rotateTo writes until the log has rotated n times.
func (w *ehistWriter) rotateTo(n int) {
	w.t.Helper()
	for w.log.Rotations() < n {
		require.False(w.t, w.writeOne(), "the log died in a rotation nothing was meant to interrupt")
	}
}

// ehistSplit separates what a reader returned into lifecycle events and
// agent output, keeping the order of each.
func ehistSplit(evs []events.Event) (lifecycle, output []events.Event) {
	for _, ev := range evs {
		if ev.Kind() == events.KindAgentOutput {
			output = append(output, ev)
		} else {
			lifecycle = append(lifecycle, ev)
		}
	}
	return lifecycle, output
}

// ehistRead reads the run log, requires the read to be clean, and requires
// the stream to be in publication order with nothing in it twice: every
// scripted event has its own timestamp, so strictly increasing times are
// both. The warning the log raises itself is left out of that check — it
// borrows the timestamp of the event whose write caused the rotation — and
// is returned with the lifecycle events like any other.
func ehistRead(t *testing.T, dir string) (lifecycle, output []events.Event) {
	t.Helper()
	got, err := ReadEventLog(dir)
	require.NoError(t, err)
	var prev events.Event
	for i, ev := range got {
		if w, ok := ev.(events.Warning); ok && w.Message == eventLogArchiveWarning {
			continue
		}
		if prev != nil {
			require.Truef(t, ev.At().After(prev.At()),
				"event %d (%s at %s) is not after the one before it (%s at %s): the stream repeats or reorders",
				i, ev.Kind(), ev.At(), prev.Kind(), prev.At())
		}
		prev = ev
	}
	return ehistSplit(got)
}

// ehistFile reads one segment on its own.
func ehistFile(t *testing.T, path string) []events.Event {
	t.Helper()
	f, err := os.Open(path)
	require.NoError(t, err)
	defer func() { _ = f.Close() }()
	evs, err := events.ReadAll(f)
	require.NoError(t, err)
	return evs
}

// ehistLogs is a slog handler that keeps every record.
type ehistLogs struct {
	mu      sync.Mutex
	records []slog.Record
}

func (h *ehistLogs) Enabled(context.Context, slog.Level) bool { return true }
func (h *ehistLogs) WithAttrs([]slog.Attr) slog.Handler       { return h }
func (h *ehistLogs) WithGroup(string) slog.Handler            { return h }
func (h *ehistLogs) Handle(_ context.Context, r slog.Record) error {
	h.mu.Lock()
	defer h.mu.Unlock()
	h.records = append(h.records, r.Clone())
	return nil
}

// at returns the records logged at a level, by message.
func (h *ehistLogs) at(level slog.Level) []string {
	h.mu.Lock()
	defer h.mu.Unlock()
	var out []string
	for _, r := range h.records {
		if r.Level == level {
			out = append(out, r.Message)
		}
	}
	return out
}

// archived sums the "archived" attribute of every "run log rotated" line.
func (h *ehistLogs) archived() (rotations int, total int64) {
	h.mu.Lock()
	defer h.mu.Unlock()
	for _, r := range h.records {
		if r.Message != "run log rotated" {
			continue
		}
		rotations++
		r.Attrs(func(a slog.Attr) bool {
			if a.Key == "archived" {
				total += a.Value.Int64()
			}
			return true
		})
	}
	return rotations, total
}

// TestEventLogKeepsLifecycleAcrossRotations is P9-38: a rotation drops the
// agent output of the segment it replaces and nothing else.
//
// It used to drop the segment. Two 64 MiB segments, nearly all of them
// output, were the last nine hours of the three-week run this was found on,
// so `sc status` and the end-of-run summary reported nine hours of it.
func TestEventLogKeepsLifecycleAcrossRotations(t *testing.T) {
	dir := t.TempDir()
	logs := &ehistLogs{}
	log, err := OpenEventLogWith(dir, EventLogOptions{MaxBytes: ehistMaxBytes, Logger: slog.New(logs)})
	require.NoError(t, err)
	w := &ehistWriter{t: t, log: log}
	w.rotateTo(5)
	for range 7 {
		require.False(t, w.writeOne())
	}
	require.NoError(t, log.Close())
	require.GreaterOrEqual(t, log.Rotations(), 3, "the point is what survives several rotations")

	history := filepath.Join(dir, EventLogHistoryName)
	rotated := filepath.Join(dir, EventLogRotatedName)
	require.Equal(t, []string{history, rotated, EventLogPath(dir)}, EventLogSegments(dir),
		"oldest first: the history, the rotated segment, the live file")

	lifecycle, output := ehistRead(t, dir)
	require.Equal(t, w.lifecycle, lifecycle, "every lifecycle event of the run, once and in order")

	// Only the recent segments' output: what the two segments hold, which is
	// the newest of what was written and not all of it.
	_, inRotated := ehistSplit(ehistFile(t, rotated))
	_, inLive := ehistSplit(ehistFile(t, EventLogPath(dir)))
	require.Equal(t, append(inRotated, inLive...), output, "agent output comes from the two segments and nowhere else")
	require.NotEmpty(t, output)
	require.Less(t, len(output), len(w.output), "the output of the segments that rotated away is gone")
	require.Equal(t, w.output[len(w.output)-len(output):], output, "and what is left is the newest of it, unbroken")

	// The history holds no output, and exactly the lifecycle events of the
	// segments that have been replaced: the ones the two segments do not.
	archivedLifecycle, archivedOutput := ehistSplit(ehistFile(t, history))
	require.Empty(t, archivedOutput, "agent output is never archived")
	require.NotEmpty(t, archivedLifecycle)
	inSegments, _ := ehistSplit(append(ehistFile(t, rotated), ehistFile(t, EventLogPath(dir))...))
	require.Equal(t, w.lifecycle, append(archivedLifecycle, inSegments...))

	// The rotation's log line says how many events it archived.
	rotations, archived := logs.archived()
	require.Equal(t, log.Rotations(), rotations)
	require.Equal(t, int64(len(archivedLifecycle)), archived)
	require.Empty(t, logs.at(slog.LevelWarn))

	// The fold `sc status` and the summary print covers the whole run too.
	s, err := SummariseLog(dir, -1)
	require.NoError(t, err)
	require.Equal(t, len(lifecycle)+len(output), s.Events)
	require.Equal(t, len(output), s.Output)
	require.Empty(t, s.Notes, "a rotation is not damage")
	want := Summarise(w.lifecycle, -1)
	require.Equal(t, want.Warnings, s.Warnings)
	require.Equal(t, len(want.Beads), len(s.Beads), "beads from the first segment are still counted")

	require.NoFileExists(t, eventLogJournalPath(dir), "a finished rotation leaves no journal")

	// The follower is unchanged: `sc watch` and `sc dash` replay the rotated
	// segment and the live file, as they did, and not the history.
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	var followed []events.Event
	for ev := range FollowEventLog(ctx, dir, FollowOptions{Poll: followPoll, Ended: func() bool { return true }}) {
		followed = append(followed, ev)
	}
	require.Equal(t, append(ehistFile(t, rotated), ehistFile(t, EventLogPath(dir))...), followed)
}

// TestEventLogHistoryKeepsALineItCannotParse: the archive throws away agent
// output and only agent output. A line it does not understand — an event
// kind a newer sc wrote, a record cut short — is kept exactly as it stands,
// because dropping what this binary cannot read is how a downgrade would
// eat a run's history.
func TestEventLogHistoryKeepsALineItCannotParse(t *testing.T) {
	dir := t.TempDir()
	log, err := OpenEventLogWith(dir, EventLogOptions{MaxBytes: ehistMaxBytes})
	require.NoError(t, err)
	w := &ehistWriter{t: t, log: log}
	for range 3 {
		require.False(t, w.writeOne())
	}

	strange := []string{
		`{"kind":"from_a_newer_sc","at":"2026-09-03T12:00:03Z","run_id":"20260903-120000-abcd","what":"ever"}`,
		`{"kind":"agent_output","at":"2026-09-03T12:00:03Z","run_id":"20260903-12`,
		`not json at all`,
		`{ "at": "2026-09-03T12:00:03Z", "kind": "bead_teleported" }`,
	}
	// The same bytes as agent output in a spelling sc does not write: still
	// agent output, still dropped.
	respelled := `{ "at": "2026-09-03T12:00:03Z", "run_id": "r", "kind": "agent_output", "agent": "eng", "line": "respelled" }`
	raw, err := os.OpenFile(EventLogPath(dir), os.O_APPEND|os.O_WRONLY, runFilePerm)
	require.NoError(t, err)
	_, err = raw.WriteString(strings.Join(append(strange, respelled), "\n") + "\n")
	require.NoError(t, err)
	require.NoError(t, raw.Close())

	// Far enough for the segment holding them to have been replaced.
	w.rotateTo(log.Rotations() + 3)
	require.NoError(t, log.Close())

	data, err := os.ReadFile(filepath.Join(dir, EventLogHistoryName))
	require.NoError(t, err)
	for _, line := range strange {
		require.Equalf(t, 1, strings.Count(string(data), line+"\n"), "the history must hold %q verbatim, once", line)
	}
	require.NotContains(t, string(data), "respelled")
	for _, line := range bytes.Split(bytes.TrimSpace(data), []byte("\n")) {
		if ev, err := events.Unmarshal(line); err == nil {
			require.NotEqual(t, events.KindAgentOutput, ev.Kind(), "the history holds no agent output that parses")
		}
	}

	// The reader skips what it cannot parse and still returns the rest.
	got, err := ReadEventLog(dir)
	require.ErrorContains(t, err, "4 lines of the run log did not parse")
	lifecycle, _ := ehistSplit(got)
	require.Equal(t, w.lifecycle, lifecycle)
}

// TestEventLogRotationIsCrashSafe kills the process at each step of a
// rotation in turn — the hook panics, so nothing after that step runs — and
// then does what a resumed run does: opens the log again and carries on
// through more rotations. Whatever step it died at, every lifecycle event
// that had reached the log is read exactly once, both from the wreck before
// anything reopens it (`sc status` on a crashed run) and afterwards.
func TestEventLogRotationIsCrashSafe(t *testing.T) {
	journalAndLive := func(journal, live bool) func(*testing.T, string) {
		return func(t *testing.T, dir string) {
			t.Helper()
			_, jerr := os.Stat(eventLogJournalPath(dir))
			_, lerr := os.Stat(EventLogPath(dir))
			require.Equal(t, journal, jerr == nil, "is there a journal")
			require.Equal(t, live, lerr == nil, "is there a live file")
		}
	}
	for _, tc := range []struct {
		name string
		step eventLogStep
		// nth is which occurrence of the step, within the rotation that is
		// interrupted, the process dies at.
		nth int
		// wreck checks the directory is in the state the step names.
		wreck func(*testing.T, string)
		// partial says the history holds part of the segment being archived.
		partial bool
	}{
		{"the journal is written and nothing is archived", eventLogJournaled, 1, journalAndLive(true, true), false},
		{"one line is archived", eventLogAppending, 1, journalAndLive(true, true), true},
		{"part of the segment is archived", eventLogAppending, 2, journalAndLive(true, true), true},
		{"the segment is archived and not yet replaced", eventLogArchived, 1, journalAndLive(true, true), true},
		{"the segment is replaced and the journal is still there", eventLogRenamed, 1, journalAndLive(true, false), false},
		{"the journal is gone and there is no live file yet", eventLogCommitted, 1, journalAndLive(false, false), false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dir := t.TempDir()
			log, err := OpenEventLogWith(dir, EventLogOptions{MaxBytes: ehistMaxBytes})
			require.NoError(t, err)
			w := &ehistWriter{t: t, log: log}

			// Two clean rotations first, so the one that dies has a rotated
			// segment to archive and a history to append to.
			w.rotateTo(2)
			historyBefore, err := eventLogFileSize(filepath.Join(dir, EventLogHistoryName))
			require.NoError(t, err)
			require.Positive(t, historyBefore, "the second rotation archived the first segment")

			seen := 0
			log.fault = func(step eventLogStep) error {
				if step == tc.step {
					if seen++; seen == tc.nth {
						panic(ehistCrash{step})
					}
				}
				return nil
			}
			crashed := false
			for !crashed {
				require.Equal(t, 2, log.Rotations(), "the third rotation was meant to die")
				crashed = w.writeOne()
			}
			// What a dead process leaves behind: its descriptors closed and
			// nothing else done.
			_ = log.f.Close()

			tc.wreck(t, dir)
			historyNow, err := eventLogFileSize(filepath.Join(dir, EventLogHistoryName))
			require.NoError(t, err)
			if tc.partial {
				require.Greater(t, historyNow, historyBefore, "the history holds lines the rotated segment still holds")
			}

			// Read as it lies, before anything repairs it.
			lifecycle, _ := ehistRead(t, dir)
			require.Equal(t, w.lifecycle, lifecycle, "the wreck reads every lifecycle event once")

			// Reopen, as a resumed run does, and rotate again.
			again, err := OpenEventLogWith(dir, EventLogOptions{MaxBytes: ehistMaxBytes})
			require.NoError(t, err)
			require.NoFileExists(t, eventLogJournalPath(dir), "opening the log settles an interrupted rotation")
			lifecycle, _ = ehistRead(t, dir)
			require.Equal(t, w.lifecycle, lifecycle, "settling it loses nothing and repeats nothing")

			w.log = again
			w.rotateTo(3)
			for range 5 {
				require.False(t, w.writeOne())
			}
			require.NoError(t, again.Close())

			lifecycle, output := ehistRead(t, dir)
			require.Equal(t, w.lifecycle, lifecycle, "no lifecycle event is missing or duplicated after the next rotations")
			require.Equal(t, w.output[len(w.output)-len(output):], output)
			require.NoFileExists(t, eventLogJournalPath(dir))

			// And the history file itself holds each archived event once.
			archived, archivedOutput := ehistSplit(ehistFile(t, filepath.Join(dir, EventLogHistoryName)))
			require.Empty(t, archivedOutput)
			require.Equal(t, w.lifecycle[:len(archived)], archived)
		})
	}
}

// TestEventLogArchiveFailureKeepsLogging: when the archive step fails, the
// rotation goes ahead the way every rotation did before there was a history
// — the oldest segment is replaced and its lifecycle events go with it —
// the run keeps its log, and one warning says so. A failed tidy-up never
// stops a run.
func TestEventLogArchiveFailureKeepsLogging(t *testing.T) {
	// ownWarnings separates the warning the log raised itself from the
	// scripted lifecycle events.
	ownWarnings := func(evs []events.Event) (own []events.Warning, rest []events.Event) {
		for _, ev := range evs {
			if w, ok := ev.(events.Warning); ok && w.Message == eventLogArchiveWarning {
				own = append(own, w)
				continue
			}
			rest = append(rest, ev)
		}
		return own, rest
	}
	// after returns the lifecycle events that went into segment n or later.
	after := func(w *ehistWriter, n int) []events.Event {
		var out []events.Event
		for i, ev := range w.lifecycle {
			if w.segment[i] >= n {
				out = append(out, ev)
			}
		}
		return out
	}

	t.Run("the history cannot be written", func(t *testing.T) {
		dir := t.TempDir()
		logs := &ehistLogs{}
		log, err := OpenEventLogWith(dir, EventLogOptions{MaxBytes: ehistMaxBytes, Logger: slog.New(logs)})
		require.NoError(t, err)
		w := &ehistWriter{t: t, log: log}
		w.rotateTo(1)

		// Something that is not a file is where the history goes, so the
		// archive of the second rotation cannot open it. This fails the same
		// way for root as for anybody else, which a permission would not.
		history := filepath.Join(dir, EventLogHistoryName)
		require.NoError(t, os.MkdirAll(filepath.Join(history, "in the way"), 0o700))

		w.rotateTo(2)
		for range 4 {
			require.False(t, w.writeOne(), "the log must go on taking events")
		}
		require.NoError(t, log.Err(), "a failed archive is not a failed log")
		require.Equal(t, []string{eventLogArchiveWarning}, logs.at(slog.LevelWarn), "one warning, in the run's own log")
		require.Empty(t, logs.at(slog.LevelError))
		require.NoFileExists(t, eventLogJournalPath(dir), "the failed archive was undone")
		require.Equal(t, []string{filepath.Join(dir, EventLogRotatedName), EventLogPath(dir)}, EventLogSegments(dir),
			"what is left is the two segments, as before there was a history")

		// The live log works: everything since the first rotation is there,
		// the first segment's lifecycle events are gone as they always used
		// to be, and the event log itself carries the one warning.
		lifecycle, _ := ehistRead(t, dir)
		own, rest := ownWarnings(lifecycle)
		require.Len(t, own, 1, "one warning, in the event log")
		require.Equal(t, SourceRun, own[0].Source)
		require.Contains(t, own[0].Err, EventLogHistoryName, "the warning carries the reason")
		require.Equal(t, after(w, 1), rest)
		require.Less(t, len(rest), len(w.lifecycle), "that rotation lost its segment's lifecycle events")

		// Once the path is clear the next rotations archive again, and
		// nothing more is lost or said.
		require.NoError(t, os.RemoveAll(history))
		w.rotateTo(4)
		require.NoError(t, log.Close())
		require.Equal(t, []string{eventLogArchiveWarning}, logs.at(slog.LevelWarn), "still one warning")
		require.FileExists(t, history)
		lifecycle, _ = ehistRead(t, dir)
		own, rest = ownWarnings(lifecycle)
		require.Len(t, own, 1)
		require.Equal(t, after(w, 1), rest, "every later lifecycle event is kept, once")
	})

	t.Run("the archive fails part of the way through", func(t *testing.T) {
		dir := t.TempDir()
		logs := &ehistLogs{}
		log, err := OpenEventLogWith(dir, EventLogOptions{MaxBytes: ehistMaxBytes, Logger: slog.New(logs)})
		require.NoError(t, err)
		w := &ehistWriter{t: t, log: log}
		w.rotateTo(2)
		history := filepath.Join(dir, EventLogHistoryName)
		before, err := os.ReadFile(history)
		require.NoError(t, err)
		require.NotEmpty(t, before)

		// The disk fills after one line of the third rotation's archive.
		full := errors.New("no space left on device")
		appended := 0
		log.fault = func(step eventLogStep) error {
			if step == eventLogAppending {
				if appended++; appended == 2 {
					return full
				}
			}
			return nil
		}
		w.rotateTo(3)
		log.fault = nil
		require.Equal(t, 2, appended, "the archive was stopped part of the way through")

		now, err := os.ReadFile(history)
		require.NoError(t, err)
		require.Equal(t, string(before), string(now), "the half-written archive was taken back out of the history")
		require.NoFileExists(t, eventLogJournalPath(dir))
		require.Equal(t, []string{eventLogArchiveWarning}, logs.at(slog.LevelWarn))
		require.NoError(t, log.Err())

		// The segment that could not be archived is the only thing lost.
		w.rotateTo(5)
		require.NoError(t, log.Close())
		require.Equal(t, []string{eventLogArchiveWarning}, logs.at(slog.LevelWarn), "still one warning")
		lifecycle, _ := ehistRead(t, dir)
		own, rest := ownWarnings(lifecycle)
		require.Len(t, own, 1)
		require.Contains(t, own[0].Err, full.Error())
		var want []events.Event
		for i, ev := range w.lifecycle {
			if w.segment[i] != 1 {
				want = append(want, ev)
			}
		}
		require.Equal(t, want, rest, "segment 1 was the one being archived; every other lifecycle event is there once")
	})
}

// TestEventLogReaderOpensAgainWhenARotationLands: a reader opens three
// files, and a rotation that lands while it does would hand it a mixture —
// the history from before and the segments from after, or the reverse —
// with one segment's lifecycle events missing or read twice. So the reader
// looks at the directory either side of opening, and opens again when it
// moved.
func TestEventLogReaderOpensAgainWhenARotationLands(t *testing.T) {
	dir := t.TempDir()
	log, err := OpenEventLogWith(dir, EventLogOptions{MaxBytes: ehistMaxBytes})
	require.NoError(t, err)
	w := &ehistWriter{t: t, log: log}
	w.rotateTo(3)

	read := func(opened func()) (lifecycle []events.Event) {
		t.Helper()
		r, closeAll, err := openEventLogStreamWith(dir, opened)
		require.NoError(t, err)
		defer closeAll()
		evs, err := events.ReadAll(r)
		require.NoError(t, err)
		lifecycle, _ = ehistSplit(evs)
		return lifecycle
	}

	// One rotation lands after the reader's first look. Its second look is
	// at a directory that has settled, so what it reads includes what that
	// rotation wrote: it did not keep the files it had opened first.
	calls := 0
	lifecycle := read(func() {
		if calls++; calls == 1 {
			w.rotateTo(log.Rotations() + 1)
		}
	})
	require.Equal(t, 2, calls, "the reader opened the segments again after the rotation")
	require.Equal(t, w.lifecycle, lifecycle, "and read every lifecycle event once, the newest included")

	// A log that rotates every time it is looked at cannot hold a reader for
	// ever: it gives up looking for a quiet moment and reads what it has.
	calls = 0
	lifecycle = read(func() {
		calls++
		w.rotateTo(log.Rotations() + 1)
	})
	require.Equal(t, eventLogOpenAttempts, calls)
	require.NotEmpty(t, lifecycle)
	require.NoError(t, log.Close())
}

// TestEventLogOutputLine pins what the archive treats as agent output: a
// whole agent_output object, in whatever spelling, and nothing else.
func TestEventLogOutputLine(t *testing.T) {
	line, err := events.Marshal(events.AgentOutput{Meta: elogAt(1), Agent: "eng-1", Line: "hello"})
	require.NoError(t, err)
	warning, err := events.Marshal(events.Warning{Meta: elogAt(2), Message: `it said "agent_output" in passing`})
	require.NoError(t, err)

	require.True(t, eventLogOutputLine(line))
	require.True(t, eventLogOutputLine(append(append([]byte("  "), line...), '\n')))
	require.True(t, eventLogOutputLine([]byte(`{ "at": "2026-09-03T12:00:00Z", "kind": "agent_output" }`)))

	require.False(t, eventLogOutputLine(warning), "a lifecycle event that mentions the kind is not output")
	require.False(t, eventLogOutputLine(line[:len(line)-5]), "a record cut short does not parse, so it is kept")
	require.False(t, eventLogOutputLine([]byte(`{"kind":"agent_output_v2","line":"x"}`)))
	require.False(t, eventLogOutputLine([]byte(`agent_output`)))
	require.False(t, eventLogOutputLine(nil))

	// The fast path is the spelling Marshal writes.
	require.True(t, bytes.HasPrefix(line, eventLogOutputPrefix))
}
