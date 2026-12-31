// Package archive persists what the agent decided and what it called.
//
// The first-year deliverable names this "AI application deploy/control
// information archiving", and the second-year deliverable feeds the same records
// back into planning. That second use is why a record keeps the intermediate
// tool calls and the guard verdict, not only the final outcome.
package archive

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"sync"

	"github.com/rs/zerolog/log"

	"github.com/ish-hcc/ai-agent-proto/internal/model"
)

const (
	fileName = "runs.jsonl"
	dirPerm  = 0o750
	filePerm = 0o640
)

// ErrNotFound is returned when no record has the asked run ID.
var ErrNotFound = errors.New("archive record not found")

// Log appends records of one type to a JSON Lines file.
//
// JSON Lines keeps the archive append-only and readable with standard tools,
// which suits a prototype whose records are meant to be inspected by hand.
//
// A line that does not hold a record, which a write cut short by a full disk
// or a power loss leaves, is skipped with a warning.
type Log[T any] struct {
	mu   sync.Mutex
	path string
	// damaged is how many damaged lines the last read found, so that only a
	// change is logged.
	damaged int
}

// Damaged is a line of a Log that holds no record.
type Damaged struct {
	// Line is its number in the file, from 1.
	Line int
	Text []byte
}

// NewLog prepares the archive directory and returns a Log writing runs.jsonl
// in it.
func NewLog[T any](dir string) (*Log[T], error) {
	if err := os.MkdirAll(dir, dirPerm); err != nil {
		return nil, fmt.Errorf("failed to prepare archive directory %q: %w", dir, err)
	}
	return &Log[T]{path: filepath.Join(dir, fileName)}, nil
}

// Path is the file the records are in.
func (l *Log[T]) Path() string { return l.path }

// Append writes one record on a line of its own. A write that fails leaves
// nothing of the record behind.
func (l *Log[T]) Append(record T) error {
	encoded, err := json.Marshal(record)
	if err != nil {
		return fmt.Errorf("failed to encode archive record: %w", err)
	}

	l.mu.Lock()
	defer l.mu.Unlock()

	file, err := os.OpenFile(l.path, os.O_APPEND|os.O_CREATE|os.O_RDWR, filePerm)
	if err != nil {
		return fmt.Errorf("failed to open archive: %w", err)
	}
	defer func() { _ = file.Close() }()

	info, err := file.Stat()
	if err != nil {
		return fmt.Errorf("failed to read the size of the archive: %w", err)
	}
	line := append(encoded, '\n')
	if size := info.Size(); size > 0 {
		last := make([]byte, 1)
		if _, err := file.ReadAt(last, size-1); err != nil {
			return fmt.Errorf("failed to read the end of the archive: %w", err)
		}
		if last[0] != '\n' {
			line = append([]byte{'\n'}, line...)
		}
	}
	if _, err := file.Write(line); err != nil {
		if terr := file.Truncate(info.Size()); terr != nil {
			log.Warn().Err(terr).Str("path", l.path).Msg("Failed to take back a partly written archive record")
		}
		return fmt.Errorf("failed to append archive record: %w", err)
	}
	return nil
}

// List reads the most recent records, newest first. A limit of zero or less
// returns every record.
//
// A prototype archive stays small enough to scan; replacing this with a query
// against the large scale repository is second-year work.
func (l *Log[T]) List(limit int) ([]T, error) {
	entries, _, err := l.readAll()
	if err != nil {
		return nil, err
	}
	records := make([]T, 0, len(entries))
	for _, e := range entries {
		records = append(records, e.record)
	}

	// Reverse in place so the newest record comes first.
	for i, j := 0, len(records)-1; i < j; i, j = i+1, j-1 {
		records[i], records[j] = records[j], records[i]
	}
	if limit > 0 && len(records) > limit {
		records = records[:limit]
	}
	return records, nil
}

// Find returns the newest record match accepts, and false when none does.
func (l *Log[T]) Find(match func(*T) bool) (*T, bool, error) {
	record, found, _, err := l.FindDamaged(match)
	return record, found, err
}

// FindDamaged is Find that also returns the damaged lines written after the
// record it found, or every damaged line when it found none: one of them may
// have been a newer record match accepts.
func (l *Log[T]) FindDamaged(match func(*T) bool) (*T, bool, []Damaged, error) {
	entries, damaged, err := l.readAll()
	if err != nil {
		return nil, false, nil, err
	}
	for i := len(entries) - 1; i >= 0; i-- {
		if !match(&entries[i].record) {
			continue
		}
		for len(damaged) > 0 && damaged[0].Line < entries[i].line {
			damaged = damaged[1:]
		}
		return &entries[i].record, true, damaged, nil
	}
	return nil, false, damaged, nil
}

// entry is one record and the number of its line.
type entry[T any] struct {
	line   int
	record T
}

// readAll reads what the file holds at the start. Records are only ever added
// behind that, so the lock is not held while they are decoded.
func (l *Log[T]) readAll() ([]entry[T], []Damaged, error) {
	file, size, err := l.open()
	if err != nil {
		if os.IsNotExist(err) {
			// Nothing archived yet is a normal state, not a failure.
			return nil, nil, nil
		}
		return nil, nil, fmt.Errorf("failed to open archive: %w", err)
	}
	defer func() { _ = file.Close() }()

	var records []entry[T]
	var damaged []Damaged
	reader := bufio.NewReaderSize(io.LimitReader(file, size), 64<<10)
	for number := 1; ; number++ {
		line, readErr := reader.ReadBytes('\n')
		if readErr != nil && !errors.Is(readErr, io.EOF) {
			return nil, nil, fmt.Errorf("failed to read archive: %w", readErr)
		}
		if line = bytes.TrimSpace(line); len(line) > 0 {
			var record T
			if err := json.Unmarshal(line, &record); err != nil {
				damaged = append(damaged, Damaged{Line: number, Text: line})
			} else {
				records = append(records, entry[T]{line: number, record: record})
			}
		}
		if readErr != nil {
			break
		}
	}
	l.warn(damaged)
	return records, damaged, nil
}

// open opens the file to read and tells its size, which is the end of a whole
// record since no write is in progress.
func (l *Log[T]) open() (*os.File, int64, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	file, err := os.Open(l.path)
	if err != nil {
		return nil, 0, err
	}
	info, err := file.Stat()
	if err != nil {
		_ = file.Close()
		return nil, 0, err
	}
	return file, info.Size(), nil
}

// warn logs the damaged lines when their number changed.
func (l *Log[T]) warn(damaged []Damaged) {
	l.mu.Lock()
	defer l.mu.Unlock()
	if len(damaged) == l.damaged {
		return
	}
	l.damaged = len(damaged)
	if len(damaged) == 0 {
		return
	}
	lines := make([]int, 0, len(damaged))
	for _, d := range damaged {
		lines = append(lines, d.Line)
	}
	log.Warn().Str("path", l.path).Ints("lines", lines).Msg("Skipped archive lines that hold no record")
}

// Store appends agent run and direct call records.
type Store struct {
	log *Log[model.ArchiveRecord]
}

// NewStore prepares the archive directory and returns a Store.
func NewStore(dir string) (*Store, error) {
	runs, err := NewLog[model.ArchiveRecord](dir)
	if err != nil {
		return nil, err
	}
	return &Store{log: runs}, nil
}

// Append writes one run record.
func (s *Store) Append(ctx context.Context, record model.ArchiveRecord) error {
	if err := s.log.Append(record); err != nil {
		return err
	}
	log.Info().Str("runId", record.RunID).Str("kind", record.Kind).
		Int("steps", len(record.Steps)).Msg("Archived run")
	return nil
}

// List reads the most recent records, newest first.
func (s *Store) List(ctx context.Context, limit int) ([]model.ArchiveRecord, error) {
	return s.log.List(limit)
}

// Get reads one record by run ID. It returns ErrNotFound when there is none.
func (s *Store) Get(ctx context.Context, runID string) (*model.ArchiveRecord, error) {
	record, found, err := s.log.Find(func(r *model.ArchiveRecord) bool { return r.RunID == runID })
	if err != nil {
		return nil, err
	}
	if !found {
		return nil, fmt.Errorf("%w: %q", ErrNotFound, runID)
	}
	return record, nil
}
