package storage

import (
	"database/sql"
	"database/sql/driver"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"unicode"

	sqlite "modernc.org/sqlite"
)

var sqliteFunctionsOnce sync.Once

func init() { registerSQLiteFunctions() }

// normalizeActivitySearchText folds case for activity search. Turkish dotted
// and dotless I variants (I, ı, İ, i) intentionally compare as the same letter
// on both sides, while all other letters use Unicode simple lowercase.
func normalizeActivitySearchText(value string) string {
	return strings.Map(func(r rune) rune {
		switch r {
		case 'I', 'ı', 'İ', 'i':
			return 'i'
		default:
			return unicode.ToLower(r)
		}
	}, value)
}

var activityNeedleCache struct {
	mu     sync.Mutex
	raw    string
	folded string
}

func foldedActivityNeedle(raw string) string {
	activityNeedleCache.mu.Lock()
	if activityNeedleCache.raw == raw && activityNeedleCache.folded != "" {
		folded := activityNeedleCache.folded
		activityNeedleCache.mu.Unlock()
		return folded
	}
	activityNeedleCache.mu.Unlock()
	folded := normalizeActivitySearchText(raw)
	activityNeedleCache.mu.Lock()
	activityNeedleCache.raw = raw
	activityNeedleCache.folded = folded
	activityNeedleCache.mu.Unlock()
	return folded
}

func isASCIIString(value string) bool {
	for index := 0; index < len(value); index++ {
		if value[index] >= 0x80 {
			return false
		}
	}
	return true
}

func containsActivityFolded(haystack, foldedNeedle string) bool {
	if foldedNeedle == "" {
		return true
	}
	if isASCIIString(foldedNeedle) && isASCIIString(haystack) {
		if len(haystack) < len(foldedNeedle) {
			return false
		}
		for i := 0; i+len(foldedNeedle) <= len(haystack); i++ {
			matched := true
			for j := 0; j < len(foldedNeedle); j++ {
				c := haystack[i+j]
				if c >= 'A' && c <= 'Z' {
					c += 'a' - 'A'
				}
				if c != foldedNeedle[j] {
					matched = false
					break
				}
			}
			if matched {
				return true
			}
		}
		return false
	}
	return strings.Contains(normalizeActivitySearchText(haystack), foldedNeedle)
}

func sqliteArgString(value driver.Value) string {
	switch typed := value.(type) {
	case nil:
		return ""
	case string:
		return typed
	case []byte:
		return string(typed)
	default:
		return fmt.Sprint(typed)
	}
}

func registerSQLiteFunctions() {
	sqliteFunctionsOnce.Do(func() {
		sqlite.MustRegisterDeterministicScalarFunction("pdm_activity_matches", 7,
			func(_ *sqlite.FunctionContext, args []driver.Value) (driver.Value, error) {
				needle := foldedActivityNeedle(sqliteArgString(args[0]))
				for _, arg := range args[1:] {
					if containsActivityFolded(sqliteArgString(arg), needle) {
						return int64(1), nil
					}
				}
				return int64(0), nil
			})
		sqlite.MustRegisterDeterministicScalarFunction("pdm_activity_details_match", 3,
			func(_ *sqlite.FunctionContext, args []driver.Value) (driver.Value, error) {
				needle := foldedActivityNeedle(sqliteArgString(args[0]))
				action := sqliteArgString(args[1])
				metadata := sqliteArgString(args[2])
				if metadata == "" {
					return int64(0), nil
				}
				keys := []string{"username", "oldUsername", "changedUsername"}
				if strings.HasPrefix(action, "runner.") {
					keys = append(keys, "name")
				}
				hasKey := false
				for _, key := range keys {
					if strings.Contains(metadata, `"`+key+`"`) {
						hasKey = true
						break
					}
				}
				if !hasKey {
					return int64(0), nil
				}
				var fields map[string]json.RawMessage
				if err := json.Unmarshal([]byte(metadata), &fields); err != nil {
					return int64(0), nil
				}
				for _, key := range keys {
					raw, ok := fields[key]
					if !ok {
						continue
					}
					var value string
					if err := json.Unmarshal(raw, &value); err != nil {
						continue
					}
					if containsActivityFolded(value, needle) {
						return int64(1), nil
					}
				}
				return int64(0), nil
			})
	})
}

// DB wraps the PDM SQLite database handle.
type DB struct {
	*sql.DB
	path string
}

// Open opens the PDM SQLite database at path and applies connection pragmas.
// SQLite is used with a single connection so per-connection pragmas apply
// predictably and writes serialize inside the PDM process.
func Open(path string) (*DB, error) {
	if path == "" {
		return nil, fmt.Errorf("database path must not be empty")
	}
	registerSQLiteFunctions()
	if path != ":memory:" {
		if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
			return nil, fmt.Errorf("create database directory: %w", err)
		}
	}

	db, err := sql.Open("sqlite", path)
	if err != nil {
		return nil, fmt.Errorf("open sqlite database: %w", err)
	}
	db.SetMaxOpenConns(1)
	db.SetMaxIdleConns(1)
	db.SetConnMaxLifetime(0)

	for _, pragma := range []string{
		"PRAGMA journal_mode = WAL",
		"PRAGMA foreign_keys = ON",
		"PRAGMA busy_timeout = 5000",
		"PRAGMA synchronous = NORMAL",
	} {
		if _, err := db.Exec(pragma); err != nil {
			_ = db.Close()
			return nil, fmt.Errorf("apply %s: %w", pragma, err)
		}
	}

	return &DB{DB: db, path: path}, nil
}

// Path reports the database path this handle was opened with.
func (db *DB) Path() string {
	return db.path
}
