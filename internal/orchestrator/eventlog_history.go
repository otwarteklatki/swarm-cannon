package orchestrator

import (
	"bufio"
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"os"
	"path/filepath"

	"github.com/otwarteklatki/swarm-cannon/internal/config"
	"github.com/otwarteklatki/swarm-cannon/internal/events"
)

// The run log's history (P9-38).
//
// The run log is bounded by rotation (P6-33): the live file rolls into
// [EventLogRotatedName] and the segment that was there is replaced. Agent
// output is what fills a segment — 133,799 of the 135,600 events two
// segments held on one three-week run — so two segments of 64 MiB covered
// its last nine hours, and `sc status` and the end-of-run summary, which
// fold the log, described nine hours of a three-week run.
//
// Output is also the part nobody needs twice: it is in agents/<agent-id>.log
// as well. So a rotation now keeps everything else. Before the rotated
// segment is replaced, every line in it that is not an [events.AgentOutput]
// is appended to [EventLogHistoryName], and the readers ([ReadEventLog],
// [SummariseLog]) read the history, then the rotated segment, then the live
// file. They see every lifecycle event of the run once, plus the output of
// the last two segments. [FollowEventLog] is unchanged: `sc watch` and `sc
// dash` replay the two segments, as before.
//
// The history file is not size-capped. Lifecycle events are a percent or
// two of a run's log, so a run would have to last years to make it matter.
//
// The archive runs inside the rotation, under the log's lock, so nothing is
// published while it reads the segment. That is about a tenth of a second
// for a full 64 MiB segment, once per 64 MiB of events.
//
// # Crash safety
//
// Appending to one file and replacing another cannot be made atomic, so the
// step is journalled. In order:
//
//  1. [eventLogJournalName] is written (atomically) with the size the
//     history has now and the size of the segment being archived.
//  2. The segment's lifecycle lines are appended to the history, which is
//     then synced.
//  3. The live file is renamed over the rotated segment.
//  4. The journal is removed.
//  5. The new live file is created.
//
// A journal therefore means "the history may hold, past the size I
// recorded, lines the rotated segment still holds too". Whether it does is
// read off the directory ([eventLogMark.unfinished]): while the live file
// exists and the rotated segment is still the size the journal recorded,
// the rename of step 3 has not happened, and the history is good only up to
// the recorded size. Once the live file is gone — step 4 comes before step
// 5 for exactly this reason — or the rotated segment is a different one,
// the rename happened, the archive is complete and the journal is stale.
//
// Both sides act on that. A reader takes the history only up to the
// recorded size while an archive is unfinished, so a run that died mid-
// rotation is never double counted, even before anything reopens it. The
// writer ([settleEventLogArchive], on open and before each archive) cuts an
// unfinished archive back to the recorded size and drops the journal; the
// live file is still over its cap, so the next write rotates and archives
// the same segment again, from the start. Nothing is lost and nothing is
// repeated wherever the process stopped.
//
// # Failure
//
// A failed archive (a full disk, a permission, a history path that is not a
// file) must not cost the run its log. The archive is undone, the rotation
// goes ahead the way every rotation did before there was a history, and one
// warning says that segment's lifecycle events are gone.

// EventLogHistoryName is the oldest segment of the run log (P9-38): every
// event that is not agent output, from the segments that have already
// fallen off the end of [EventLogRotatedName]. It exists only once a
// rotation had something to keep.
const EventLogHistoryName = "events.history.jsonl"

// eventLogJournalName is the rotation journal. It exists only while a
// segment's lifecycle lines are being moved into the history, and after a
// process that died doing so.
const eventLogJournalName = "events.history.journal"

// eventLogArchiveWarning is the one warning a rotation raises when it could
// not archive the segment it replaced. docs/troubleshooting.md documents it.
const eventLogArchiveWarning = "the run log rotated without archiving its oldest segment: " +
	"the lifecycle events in it are lost"

// eventLogCopyBuffer is the buffer the archive step reads the rotated
// segment and writes the history through.
const eventLogCopyBuffer = 256 << 10

// eventLogStep names a point inside a rotation. Production does nothing
// with it; the tests that interrupt a rotation there do ([EventLog.fault]).
type eventLogStep string

const (
	// eventLogJournaled: the journal is on disk and nothing has been
	// appended to the history yet.
	eventLogJournaled eventLogStep = "journaled"
	// eventLogAppending: one more line has reached the history file.
	eventLogAppending eventLogStep = "appending"
	// eventLogArchived: the whole segment is archived and synced; the
	// rename has not happened.
	eventLogArchived eventLogStep = "archived"
	// eventLogRenamed: the live file has replaced the rotated segment; the
	// journal is still there and there is no live file.
	eventLogRenamed eventLogStep = "renamed"
	// eventLogCommitted: the journal is gone; the new live file does not
	// exist yet.
	eventLogCommitted eventLogStep = "committed"
)

// at reports a step to the test seam. An error it returns is treated as an
// I/O failure at that step; a test that wants a crash panics instead, which
// leaves the directory exactly as a killed process would have.
func (l *EventLog) at(step eventLogStep) error {
	if l.fault == nil {
		return nil
	}
	return l.fault(step)
}

// eventLogJournal is the content of [eventLogJournalName].
type eventLogJournal struct {
	// HistoryBytes is how long the history file was before the archive it
	// guards appended anything.
	HistoryBytes int64 `json:"history_bytes"`
	// RotatedBytes is the size of the rotated segment being archived, which
	// is how a later reader tells that segment from the one that replaces
	// it.
	RotatedBytes int64 `json:"rotated_bytes"`
}

// eventLogJournalPath returns the journal's path in a run directory.
func eventLogJournalPath(dir string) string { return filepath.Join(dir, eventLogJournalName) }

// writeEventLogJournal puts the journal on disk before anything it guards
// is written: a temporary file, synced, renamed into place.
func writeEventLogJournal(dir string, j eventLogJournal) error {
	path := eventLogJournalPath(dir)
	data, err := json.Marshal(j)
	if err != nil {
		return fmt.Errorf("orchestrator: write %s: %w", path, err)
	}
	if err := config.WriteAtomic(path, append(data, '\n'), runFilePerm); err != nil {
		return fmt.Errorf("orchestrator: write %s: %w", path, err)
	}
	syncEventLogDir(dir)
	return nil
}

// removeEventLogJournal drops the journal. One that is not there is not an
// error.
func removeEventLogJournal(dir string) error {
	path := eventLogJournalPath(dir)
	err := os.Remove(path)
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	if err != nil {
		return fmt.Errorf("orchestrator: rotate %s: %w", path, err)
	}
	syncEventLogDir(dir)
	return nil
}

// eventLogMark is one observation of everything a rotation changes on
// disk: the journal, and which files the two segment names point at. Two
// equal marks taken either side of opening the segments mean no rotation
// moved anything in between ([openEventLogStream]).
type eventLogMark struct {
	// journal is the journal's content, and pending says there is one that
	// could be read. raw is its bytes, which is what tells two journals
	// apart.
	journal eventLogJournal
	pending bool
	raw     string
	// rotated and live describe the files behind [EventLogRotatedName] and
	// [EventLogName], nil when the name is not there.
	rotated os.FileInfo
	live    os.FileInfo
}

// eventLogMarkOf observes a run directory. Nothing in it fails: a file that
// cannot be read is a file that is not there.
func eventLogMarkOf(dir string) eventLogMark {
	var m eventLogMark
	if raw, err := os.ReadFile(eventLogJournalPath(dir)); err == nil { //nolint:gosec // the run directory sc owns (D-23).
		m.raw = string(raw)
		var j eventLogJournal
		if json.Unmarshal(raw, &j) == nil && j.HistoryBytes >= 0 && j.RotatedBytes >= 0 {
			m.journal, m.pending = j, true
		}
	}
	if info, err := os.Stat(filepath.Join(dir, EventLogRotatedName)); err == nil {
		m.rotated = info
	}
	if info, err := os.Stat(filepath.Join(dir, EventLogName)); err == nil {
		m.live = info
	}
	return m
}

// unfinished reports whether the journal guards an archive whose rename has
// not happened, so that the history, past [eventLogJournal.HistoryBytes],
// holds lines the rotated segment holds as well.
//
// The live file being there is the test: the rename takes it away, and the
// journal is removed before the next one is created. The size of the
// rotated segment is the second lock on the same door, for the one case
// that order cannot cover — a journal that could not be removed after the
// rename — where the rotated segment is by then a different file.
func (m eventLogMark) unfinished() bool {
	return m.pending && m.live != nil && m.rotated != nil && m.rotated.Size() == m.journal.RotatedBytes
}

// same reports whether two observations saw the same journal and the same
// two files.
//
// The rotated segment is compared by size and modification time as well as
// by identity. It never changes once it is rotated, and a filesystem hands a
// freed inode number to the next file created, so after two rotations the
// name can point at a different file with the number it had before.
func (m eventLogMark) same(o eventLogMark) bool {
	if m.raw != o.raw || !sameEventLogFile(m.rotated, o.rotated) || !sameEventLogFile(m.live, o.live) {
		return false
	}
	return m.rotated == nil ||
		(m.rotated.Size() == o.rotated.Size() && m.rotated.ModTime().Equal(o.rotated.ModTime()))
}

// sameEventLogFile is [os.SameFile] for a name that may not be there.
func sameEventLogFile(a, b os.FileInfo) bool {
	if a == nil || b == nil {
		return a == nil && b == nil
	}
	return os.SameFile(a, b)
}

// syncEventLogDir makes a rename or a removal in the run directory durable,
// so that a machine losing power cannot keep the lines an archive appended
// and lose the journal that guards them. It is best effort: not every
// platform can sync a directory, and a process that is merely killed never
// needed it.
func syncEventLogDir(dir string) {
	d, err := os.Open(dir) //nolint:gosec // the run directory sc owns (D-23).
	if err != nil {
		return
	}
	_ = d.Sync()
	_ = d.Close()
}

// settleEventLogArchive resolves whatever an interrupted or failed archive
// left in a run directory, and is a no-op when there is no journal. An
// unfinished archive is undone — the history is cut back to the size the
// journal recorded — so that the rotation it belonged to can be done again
// from the start; a finished one only has its journal removed. It is safe
// to run any number of times.
func settleEventLogArchive(dir string) error {
	if _, err := os.Lstat(eventLogJournalPath(dir)); errors.Is(err, os.ErrNotExist) {
		return nil
	}
	if m := eventLogMarkOf(dir); m.unfinished() {
		if err := truncateEventLogHistory(dir, m.journal.HistoryBytes); err != nil {
			return err
		}
	}
	return removeEventLogJournal(dir)
}

// truncateEventLogHistory cuts the history file back to size. A history
// that was created by the archive being undone (size zero) is removed, so
// an undone archive leaves no empty segment behind; anything that is not a
// regular file is left alone.
func truncateEventLogHistory(dir string, size int64) error {
	path := filepath.Join(dir, EventLogHistoryName)
	info, err := os.Stat(path)
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	if err != nil {
		return fmt.Errorf("orchestrator: stat %s: %w", path, err)
	}
	if !info.Mode().IsRegular() {
		return nil
	}
	if size <= 0 {
		if err := os.Remove(path); err != nil && !errors.Is(err, os.ErrNotExist) {
			return fmt.Errorf("orchestrator: write %s: %w", path, err)
		}
		return nil
	}
	if info.Size() <= size {
		return nil
	}
	f, err := os.OpenFile(path, os.O_WRONLY, runFilePerm) //nolint:gosec // the run directory sc owns (D-23).
	if err != nil {
		return fmt.Errorf("orchestrator: open %s: %w", path, err)
	}
	if err := f.Truncate(size); err != nil {
		_ = f.Close()
		return fmt.Errorf("orchestrator: write %s: %w", path, err)
	}
	if err := f.Sync(); err != nil {
		_ = f.Close()
		return fmt.Errorf("orchestrator: sync %s: %w", path, err)
	}
	if err := f.Close(); err != nil {
		return fmt.Errorf("orchestrator: close %s: %w", path, err)
	}
	return nil
}

// eventLogFileSize is the size of a file, zero for one that is not there.
func eventLogFileSize(path string) (int64, error) {
	info, err := os.Stat(path)
	if errors.Is(err, os.ErrNotExist) {
		return 0, nil
	}
	if err != nil {
		return 0, fmt.Errorf("orchestrator: stat %s: %w", path, err)
	}
	return info.Size(), nil
}

// eventLogOutputPrefix is how every line [events.Marshal] writes for an
// [events.AgentOutput] begins: the kind is spliced in as the first member.
var eventLogOutputPrefix = []byte(`{"kind":"` + string(events.KindAgentOutput) + `"`)

// eventLogOutputLine reports whether one line of a run log is an agent
// output event, which is the only kind of line the archive leaves behind.
//
// It errs towards keeping. A line counts as output only when it is a whole
// JSON object whose kind is agent_output; a line that does not parse — a
// record cut short, a kind written by a newer sc — is not output, and is
// kept exactly as it stands. The check has to be cheap, because output is
// nearly every line of a 64 MiB segment and the log's lock is held while it
// is read: the prefix decides, and [json.Valid] is one pass with no
// allocation.
func eventLogOutputLine(line []byte) bool {
	line = bytes.TrimSpace(line)
	if bytes.HasPrefix(line, eventLogOutputPrefix) {
		return json.Valid(line)
	}
	if !bytes.Contains(line, []byte(events.KindAgentOutput)) {
		return false
	}
	// Not the spelling sc writes, but possibly the same thing in another
	// one: whitespace, or the kind somewhere other than first.
	var env struct {
		Kind events.Kind `json:"kind"`
	}
	return json.Unmarshal(line, &env) == nil && env.Kind == events.KindAgentOutput
}

// archiveLocked moves the lifecycle lines of the rotated segment into the
// history before a rotation replaces it, and returns how many it moved. The
// caller holds l.mu.
//
// It leaves the journal in place on success: the rename that follows is
// what makes the archive final, and [EventLog.rotateLocked] removes the
// journal after it. On failure it has undone what it wrote, as far as it
// could, and the error is the reason — the caller rotates anyway.
func (l *EventLog) archiveLocked(dir string) (int, error) {
	if err := settleEventLogArchive(dir); err != nil {
		return 0, err
	}
	rotated := filepath.Join(dir, EventLogRotatedName)
	src, err := os.Open(rotated) //nolint:gosec // the run directory sc owns (D-23).
	if errors.Is(err, os.ErrNotExist) {
		return 0, nil // the first rotation: nothing is about to fall off the end
	}
	if err != nil {
		return 0, fmt.Errorf("orchestrator: read %s: %w", rotated, err)
	}
	defer func() { _ = src.Close() }()
	info, err := src.Stat()
	if err != nil {
		return 0, fmt.Errorf("orchestrator: stat %s: %w", rotated, err)
	}

	n, err := l.appendHistoryLocked(dir, src, info.Size())
	if err == nil {
		err = l.at(eventLogArchived)
	}
	if err != nil {
		// Undo it: the live file is still there and the rotated segment is
		// still the one the journal names, which is the unfinished state
		// settleEventLogArchive cuts back.
		return 0, errors.Join(err, settleEventLogArchive(dir))
	}
	return n, nil
}

// appendHistoryLocked copies every line of the rotated segment that is not
// agent output onto the end of the history file, in order and verbatim, and
// syncs it. The journal is written just before the first line is, so a
// segment that was all output touches neither file.
func (l *EventLog) appendHistoryLocked(dir string, src io.Reader, rotatedBytes int64) (int, error) {
	history := filepath.Join(dir, EventLogHistoryName)
	var (
		out *os.File
		w   *bufio.Writer
		n   int
	)
	// Closing is all this does, so a test that panics through here leaves
	// on disk what a killed process would: nothing the buffer still held.
	defer func() {
		if out != nil {
			_ = out.Close()
		}
	}()

	r := bufio.NewReaderSize(src, eventLogCopyBuffer)
	for {
		line, rerr := r.ReadBytes('\n')
		if len(bytes.TrimSpace(line)) > 0 && !eventLogOutputLine(line) {
			if out == nil {
				base, err := eventLogFileSize(history)
				if err != nil {
					return 0, err
				}
				if err := writeEventLogJournal(dir, eventLogJournal{HistoryBytes: base, RotatedBytes: rotatedBytes}); err != nil {
					return 0, err
				}
				if err := l.at(eventLogJournaled); err != nil {
					return 0, err
				}
				// openEventLogFile closes off a line an earlier failure left
				// torn, so this segment's first line cannot be glued to it.
				f, _, err := openEventLogFile(history)
				if err != nil {
					return 0, err
				}
				out, w = f, bufio.NewWriterSize(f, eventLogCopyBuffer)
			}
			if _, err := w.Write(line); err != nil {
				return n, fmt.Errorf("orchestrator: write %s: %w", history, err)
			}
			if line[len(line)-1] != '\n' {
				if err := w.WriteByte('\n'); err != nil {
					return n, fmt.Errorf("orchestrator: write %s: %w", history, err)
				}
			}
			n++
			if l.fault != nil {
				// A test is about to stop the copy here, and what it finds on
				// disk has to be what was copied so far.
				if err := w.Flush(); err != nil {
					return n, fmt.Errorf("orchestrator: write %s: %w", history, err)
				}
				if err := l.fault(eventLogAppending); err != nil {
					return n, err
				}
			}
		}
		if errors.Is(rerr, io.EOF) {
			break
		}
		if rerr != nil {
			return n, fmt.Errorf("orchestrator: read %s: %w", filepath.Join(dir, EventLogRotatedName), rerr)
		}
	}
	if out == nil {
		return 0, nil
	}
	if err := w.Flush(); err != nil {
		return n, fmt.Errorf("orchestrator: write %s: %w", history, err)
	}
	if err := out.Sync(); err != nil {
		return n, fmt.Errorf("orchestrator: sync %s: %w", history, err)
	}
	return n, nil
}

// warnArchiveLocked says, once for the rotation that could not archive,
// that a segment's lifecycle events went with it: a line in the run's own
// log, and a warning in the event log itself so that everything reading it
// — `sc status`, `sc watch`, the summary's notice count — reports it. The
// caller holds l.mu and has already opened the new live file.
//
// The warning is stamped from the event whose write caused the rotation.
// The log sits underneath the run's bus rather than on it, so this is the
// one event the file holds that the bus never carried.
func (l *EventLog) warnArchiveLocked(trigger events.Event, cause error) {
	l.log.Warn(eventLogArchiveWarning, slog.String("path", l.path), slog.Any("err", cause))
	if trigger == nil {
		return
	}
	if err := l.w.Write(events.Warning{
		Meta:    events.MetaAt(trigger.RunID(), trigger.At()),
		Source:  SourceRun,
		Message: eventLogArchiveWarning,
		Err:     cause.Error(),
	}); err == nil {
		l.size = l.cw.n
	}
}
