package sqlite

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"slices"
	"strings"

	"github.com/ncruces/go-sqlite3"
	"github.com/ncruces/go-sqlite3/driver"
)

// ErrStatementNotAccepted is RunIndexStatement's refusal of a statement it does
// not run.
var ErrStatementNotAccepted = errors.New("cyoda index runs exactly one statement, of one of these kinds: " +
	"CREATE [UNIQUE] INDEX, DROP INDEX, REINDEX, ANALYZE, VACUUM (without INTO), PRAGMA integrity_check")

// errIntegrityProblems is the failure of a PRAGMA integrity_check whose report
// is not "ok".
var errIntegrityProblems = errors.New("integrity check found problems")

// IndexStatementResult is what RunIndexStatement ran and what it returned.
type IndexStatementResult struct {
	// Kind is the statement's kind, as ErrStatementNotAccepted names it,
	// without the optional UNIQUE.
	Kind string
	// Output is the first column of each row the statement returned, in
	// order: the report of PRAGMA integrity_check, and nothing for the other
	// kinds.
	Output []string
}

// RunIndexStatement runs one statement that creates, drops or maintains an
// index on the database file the configuration getenv reads names
// (CYODA_SQLITE_PATH), on a connection with the plugin's SQL functions. An
// index over one of them is created, rebuilt, analysed and checked only on
// such a connection, and a VACUUM of a file with one rewrites it only there.
//
// The statement is one of the kinds ErrStatementNotAccepted names, with
// nothing after it but whitespace, semicolons and comments; anything else is
// refused with ErrStatementNotAccepted before it runs. The file must exist and
// is opened as the store opens it, under its exclusive lock: a file another
// process has open is refused. Its schema must be the binary's: nothing is
// migrated. A PRAGMA integrity_check that reports problems fails, with the
// report as the result's Output.
func RunIndexStatement(ctx context.Context, getenv func(string) string, statement string) (res IndexStatementResult, err error) {
	kind, ok := indexStatementKind(statement)
	if !ok {
		return res, ErrStatementNotAccepted
	}
	res.Kind = kind
	cfg, err := parseConfig(getenv)
	if err != nil {
		return res, err
	}
	if _, err := os.Stat(cfg.Path); err != nil {
		if errors.Is(err, fs.ErrNotExist) {
			return res, fmt.Errorf("no database file at %s", cfg.Path)
		}
		return res, fmt.Errorf("read the database file: %w", err)
	}
	fl, err := lockDatabase(cfg.Path)
	if errors.Is(err, errDatabaseInUse) {
		return res, fmt.Errorf("%w; stop it and run cyoda index again", err)
	}
	if err != nil {
		return res, err
	}
	defer func() {
		if uerr := fl.Unlock(); uerr != nil && err == nil {
			err = fmt.Errorf("release the file lock: %w", uerr)
		}
	}()

	// mode=rw: the file is opened, never created.
	db, err := openDB(fmt.Sprintf("file:%s?mode=rw&_txlock=immediate", cfg.Path))
	if err != nil {
		return res, fmt.Errorf("open sqlite: %w", err)
	}
	defer func() {
		if cerr := db.Close(); cerr != nil && err == nil {
			err = fmt.Errorf("close sqlite: %w", cerr)
		}
	}()
	db.SetMaxOpenConns(1)
	if err := applyPragmas(db, cfg); err != nil {
		return res, fmt.Errorf("apply pragmas: %w", err)
	}
	if err := assertMinVersion(db); err != nil {
		return res, err
	}
	dbVersion, maxVersion, err := schemaVersions(ctx, db)
	if err != nil {
		return res, err
	}
	if dbVersion < maxVersion {
		return res, fmt.Errorf("database schema version %d is older than this binary's (%d): start cyoda-go once with CYODA_SQLITE_AUTO_MIGRATE=true (the default), which migrates it, then run cyoda index again", dbVersion, maxVersion)
	}

	conn, err := db.Conn(ctx)
	if err != nil {
		return res, fmt.Errorf("open sqlite connection: %w", err)
	}
	defer conn.Close()
	err = conn.Raw(func(dc any) error {
		c := dc.(driver.Conn).Raw()
		if old := c.SetInterrupt(ctx); old != ctx {
			defer c.SetInterrupt(old)
		}
		stmt, tail, err := c.Prepare(statement)
		if err != nil {
			return fmt.Errorf("prepare %s: %w", kind, err)
		}
		defer stmt.Close()
		if err := noFurtherStatement(c, tail); err != nil {
			return err
		}
		for stmt.Step() {
			res.Output = append(res.Output, stmt.ColumnText(0))
		}
		if err := stmt.Err(); err != nil {
			return fmt.Errorf("run %s: %w", kind, err)
		}
		return nil
	})
	if err != nil {
		return res, err
	}
	if kind == "PRAGMA integrity_check" && !slices.Equal(res.Output, []string{"ok"}) {
		return res, errIntegrityProblems
	}
	return res, nil
}

// noFurtherStatement refuses a tail, what SQLite left of the text after its
// first statement, that holds another statement: SQLite compiles one from it,
// or fails trying. Whitespace, semicolons and comments compile to nothing.
func noFurtherStatement(c *sqlite3.Conn, tail string) error {
	for tail != "" {
		stmt, rest, err := c.Prepare(tail)
		if err != nil || stmt != nil {
			if stmt != nil {
				stmt.Close()
			}
			return fmt.Errorf("another statement follows the first: %w", ErrStatementNotAccepted)
		}
		tail = rest
	}
	return nil
}

// indexStatementKind returns the kind of the statement whose first words, in
// any letter case and with comments between them, are those of a kind
// RunIndexStatement runs, and false for any other statement, VACUUM INTO
// included.
func indexStatementKind(statement string) (string, bool) {
	sc := sqlScanner{s: statement}
	switch sc.word() {
	case "create":
		w := sc.word()
		if w == "unique" {
			w = sc.word()
		}
		if w == "index" {
			return "CREATE INDEX", true
		}
	case "drop":
		if sc.word() == "index" {
			return "DROP INDEX", true
		}
	case "reindex":
		return "REINDEX", true
	case "analyze":
		return "ANALYZE", true
	case "vacuum":
		// VACUUM [schema-name], which rewrites the file in place. VACUUM INTO,
		// which writes a copy elsewhere, is not maintenance of the file: INTO
		// and its file name are more than one schema name.
		if sc.atEnd() {
			return "VACUUM", true
		}
		if sc.schemaName() && sc.atEnd() {
			return "VACUUM", true
		}
	case "pragma":
		// PRAGMA [schema-name.]integrity_check
		if start := sc.i; !sc.schemaName() || !sc.punct('.') {
			sc.i = start
		}
		if sc.word() == "integrity_check" {
			return "PRAGMA integrity_check", true
		}
	}
	return "", false
}

// sqlScanner reads the words of SQL text, skipping the whitespace and
// comments before each.
type sqlScanner struct {
	s string
	i int
}

// word returns the next bare word in lower case, or "" when the next token is
// not one.
func (sc *sqlScanner) word() string {
	sc.skip()
	start := sc.i
	for sc.i < len(sc.s) && isWordByte(sc.s[sc.i]) {
		sc.i++
	}
	return asciiLower(sc.s[start:sc.i])
}

// schemaName consumes the next token when it is a name as SQLite reads a
// schema name: a bare word, or an identifier in double quotes or backticks
// (a doubled quote character standing for one) or in square brackets.
func (sc *sqlScanner) schemaName() bool {
	if sc.word() != "" {
		return true
	}
	if sc.i == len(sc.s) {
		return false
	}
	var end string
	switch sc.s[sc.i] {
	case '"':
		end = `"`
	case '`':
		end = "`"
	case '[':
		end = "]"
	default:
		return false
	}
	for i := sc.i + 1; i < len(sc.s); i++ {
		if sc.s[i:i+1] != end {
			continue
		}
		if end != "]" && i+1 < len(sc.s) && sc.s[i+1:i+2] == end {
			i++ // a doubled quote is one quote character
			continue
		}
		sc.i = i + 1
		return true
	}
	return false // unterminated
}

// punct consumes the next token when it is the character b.
func (sc *sqlScanner) punct(b byte) bool {
	sc.skip()
	if sc.i < len(sc.s) && sc.s[sc.i] == b {
		sc.i++
		return true
	}
	return false
}

// atEnd reports whether the statement ends at the next token: the text ends
// or a semicolon follows.
func (sc *sqlScanner) atEnd() bool {
	sc.skip()
	return sc.i == len(sc.s) || sc.s[sc.i] == ';'
}

// skip moves past whitespace, "--" comments and "/* */" comments.
func (sc *sqlScanner) skip() {
	for sc.i < len(sc.s) {
		switch {
		case strings.IndexByte(" \t\n\f\r", sc.s[sc.i]) >= 0: // SQLite's whitespace
			sc.i++
		case strings.HasPrefix(sc.s[sc.i:], "--"):
			end := strings.IndexByte(sc.s[sc.i:], '\n')
			if end < 0 {
				sc.i = len(sc.s)
			} else {
				sc.i += end + 1
			}
		case strings.HasPrefix(sc.s[sc.i:], "/*"):
			end := strings.Index(sc.s[sc.i+2:], "*/")
			if end < 0 {
				sc.i = len(sc.s)
			} else {
				sc.i += 2 + end + 2
			}
		default:
			return
		}
	}
}

// asciiLower folds the ASCII letters of s to lower case and leaves every
// other byte as it is: SQLite compares keywords and identifiers ignoring case
// on ASCII letters only.
func asciiLower(s string) string {
	b := []byte(s)
	for i, c := range b {
		if c >= 'A' && c <= 'Z' {
			b[i] = c + ('a' - 'A')
		}
	}
	return string(b)
}

func isWordByte(b byte) bool {
	return b == '_' || b == '$' || b >= '0' && b <= '9' || b >= 'a' && b <= 'z' || b >= 'A' && b <= 'Z' || b >= 0x80
}
