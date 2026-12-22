package runtimelog

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"log"
	"log/slog"
	"mcmods-cn-backend/internal/diagnostic"
	"os"
	"strings"
	"sync"
	"time"

	"github.com/jackc/pgx/v5/pgconn"

	"mcmods-cn-backend/internal/database"
)

const (
	defaultCapacity = 5000
	maxLineBytes    = 32 << 10
)

// Entry is one real line emitted through Go's process-wide standard logger.
// Line retains the console representation so the administration UI shows the
// same message operators see in the backend terminal.
type Entry struct {
	ID        uint64    `json:"id"`
	CreatedAt time.Time `json:"createdAt"`
	Level     string    `json:"level"`
	Line      string    `json:"line"`
}

// Store is a bounded, process-local ring buffer. Runtime logs are operational
// state rather than business facts, so losing the previous process's buffer on
// restart is intentional. Persistent system events continue to use app_logs.
type Store struct {
	mu                  sync.RWMutex
	entries             []Entry
	capacity            int
	start               int
	size                int
	nextID              uint64
	partial             []byte
	discardUntilNewline bool
}

var processStore = NewStore(defaultCapacity)

func NewStore(capacity int) *Store {
	if capacity < 1 {
		capacity = 1
	}
	return &Store{capacity: capacity, entries: make([]Entry, capacity)}
}

// Install makes slog the single process logging pipeline. SetDefault also
// bridges the standard log package through this handler, so structured and
// legacy records reach stderr and the bounded administration view together.
// It must run before the first application log line is written.
func Install() {
	output := io.MultiWriter(os.Stderr, processStore)
	logger := NewLogger(output, os.Getenv("LOG_FORMAT"))
	slog.SetDefault(logger)
	log.SetFlags(0)
	log.SetPrefix("")
	log.SetOutput(legacyLogBridge{logger: logger})
}

func NewLogger(out io.Writer, format string) *slog.Logger {
	opts := &slog.HandlerOptions{Level: slog.LevelInfo, ReplaceAttr: redactDatabaseError}
	var h slog.Handler = slog.NewTextHandler(out, opts)
	if format == "json" {
		h = slog.NewJSONHandler(out, opts)
	}
	host, _ := os.Hostname()
	env := func(k, d string) string {
		if v := os.Getenv(k); v != "" {
			return v
		}
		return d
	}
	return slog.New(h).With("service", "mcmods-cn-backend", "role", env("APP_ROLE", "all"), "zone", env("APP_ZONE", "local"), "pod", env("POD_NAME", host), "node", env("NODE_NAME", host), "release", env("APP_RELEASE", "dev"))
}

// PostgreSQL errors may include connection details, SQL or the offending data.
func redactDatabaseError(groups []string, attr slog.Attr) slog.Attr {
	for _, group := range groups {
		if diagnostic.SensitiveKey(group) {
			return slog.Attr{}
		}
	}
	if diagnostic.SensitiveKey(attr.Key) {
		return slog.String(attr.Key, "[redacted]")
	}
	if attr.Value.Kind() == slog.KindString {
		return slog.String(attr.Key, diagnostic.Safe(attr.Value.String()))
	}
	if attr.Value.Kind() != slog.KindAny {
		return attr
	}
	err, ok := attr.Value.Any().(error)
	if !ok {
		if _, ok := attr.Value.Any().(slog.Level); ok {
			return attr
		}
		return slog.String(attr.Key, "[redacted]")
	}
	var statement *pgconn.PgError
	var connection *pgconn.ConnectError
	var configuration *pgconn.ParseConfigError
	switch {
	case errors.As(err, &statement):
		err = statement
	case errors.As(err, &connection):
		err = connection
	case errors.As(err, &configuration):
		err = configuration
	default:
		return slog.String(attr.Key, diagnostic.Safe(err.Error()))
	}
	attr.Value = slog.StringValue(database.RedactedError("database", err).Error())
	return attr
}

type legacyLogBridge struct {
	logger *slog.Logger
}

func (bridge legacyLogBridge) Write(payload []byte) (int, error) {
	raw := strings.TrimRight(string(payload), "\r\n")
	clean := diagnostic.Safe(raw)
	if clean == "[redacted]" {
		bridge.logger.Log(context.Background(), legacySlogLevel(raw), clean)
		return len(payload), nil
	}
	for _, line := range strings.Split(clean, "\n") {
		line = strings.TrimSpace(line)
		if line == "" {
			continue
		}
		bridge.logger.Log(context.Background(), legacySlogLevel(line), line)
	}
	return len(payload), nil
}

func Entries() []Entry {
	return processStore.Entries()
}

func (s *Store) Entries() []Entry {
	s.mu.RLock()
	defer s.mu.RUnlock()
	result := make([]Entry, s.size)
	for index := range result {
		result[index] = s.entries[(s.start+index)%s.capacity]
	}
	return result
}

func (s *Store) Write(payload []byte) (int, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	originalLength := len(payload)
	for len(payload) > 0 {
		part, rest, complete := bytes.Cut(payload, []byte{'\n'})
		payload = rest
		if s.discardUntilNewline {
			s.discardUntilNewline = !complete
			continue
		}

		remaining := maxLineBytes - len(s.partial)
		truncated := len(part) > remaining
		part = part[:min(len(part), remaining)]
		if !complete && !truncated {
			s.partial = append(s.partial, part...)
			continue
		}
		if len(s.partial) != 0 {
			s.partial = append(s.partial, part...)
			part = s.partial
		}
		s.appendLineLocked(part, truncated)
		s.partial = s.partial[:0]
		s.discardUntilNewline = truncated && !complete
	}
	return originalLength, nil
}

func (s *Store) appendLineLocked(payload []byte, truncated bool) {
	line := string(bytes.TrimRight(payload, "\r"))
	if truncated {
		line += " …[truncated]"
	}
	if line == "" {
		return
	}
	createdAt := time.Now()
	if strings.HasPrefix(line, "time=") {
		rawTime := strings.TrimPrefix(strings.SplitN(line, " ", 2)[0], "time=")
		if parsed, err := time.Parse(time.RFC3339Nano, rawTime); err == nil {
			createdAt = parsed
		}
	} else if len(line) >= 19 {
		if parsed, err := time.ParseInLocation("2006/01/02 15:04:05", line[:19], time.Local); err == nil {
			createdAt = parsed
		}
	}
	level := inferLevel(line)
	if strings.HasPrefix(line, "{") {
		var event struct {
			Time  time.Time
			Level string
		}
		if json.Unmarshal(payload, &event) == nil && !event.Time.IsZero() {
			createdAt = event.Time
			level = inferLevel("level=" + event.Level)
		}
	}
	s.nextID++
	entry := Entry{ID: s.nextID, CreatedAt: createdAt, Level: level, Line: line}
	if s.size < s.capacity {
		s.entries[(s.start+s.size)%s.capacity] = entry
		s.size++
		return
	}
	s.entries[s.start] = entry
	s.start = (s.start + 1) % s.capacity
}

func inferLevel(line string) string {
	fields := line
	if strings.HasPrefix(fields, "time=") {
		_, fields, _ = strings.Cut(fields, " ")
	}
	header, _, _ := strings.Cut(fields, " ")
	if value, ok := strings.CutPrefix(header, "level="); ok {
		level, _, _ := strings.Cut(value, "+")
		switch strings.ToUpper(level) {
		case "ERROR":
			return "error"
		case "WARN":
			return "warn"
		case "INFO", "DEBUG":
			return "info"
		}
	}
	return inferLegacyLevel(line)
}

func inferLegacyLevel(value string) string {
	value = strings.ToLower(value)
	for _, marker := range []string{"panic", "fatal", "error", "failed", "failure"} {
		if strings.Contains(value, marker) {
			return "error"
		}
	}
	for _, marker := range []string{"warning", "warn", "unavailable", "degraded", "retry"} {
		if strings.Contains(value, marker) {
			return "warn"
		}
	}
	return "info"
}

func legacySlogLevel(line string) slog.Level {
	switch inferLegacyLevel(line) {
	case "error":
		return slog.LevelError
	case "warn":
		return slog.LevelWarn
	default:
		return slog.LevelInfo
	}
}
