//go:build js && wasm

package wasmsqlite

import (
	"fmt"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"syscall/js"
)

// APIOO adapts the JavaScript SQLite OO API to work with our Go driver.
// It uses sqlite3.oo1.OpfsDb (or sqlite3.oo1.DB) directly inside the Go
// WASM Worker, so SQLite and Go share the same Worker thread and there
// is no nested Worker bridge.
type APIOO struct {
	sqlite   js.Value
	database js.Value
	mu       sync.Mutex
	// unlockASAP releases the OPFS sync access handle after each operation.
	// Set before Open.
	unlockASAP bool
}

// NewAPIOO creates a new OO API.
func NewAPIOO() (*APIOO, error) {
	return &APIOO{}, nil
}

// module caches the one SQLite JS module of this Worker.
//
// sqlite3InitModule() can run only once per Worker: the Emscripten build
// consumes a one-shot global init state, so a second call fails inside the
// module loader ("globalThis.sqlite3InitModuleState is missing", then
// "Cannot read properties of undefined (reading 'has')"). Every database/sql
// connection — including every retry of a failed open — constructs a new
// APIOO, so the initialized module must belong to the Worker, not to one
// adapter. A failed init is cached too: the one-shot state is already spent,
// so a retry in the same Worker cannot succeed and would only mask the real
// error with the loader's TypeError.
var (
	moduleOnce  sync.Once
	moduleValue js.Value
	moduleErr   error
)

// sqliteModule returns the Worker's initialized SQLite JS module.
func sqliteModule() (js.Value, error) {
	moduleOnce.Do(func() {
		if js.Global().Get("sqlite3InitModule").IsUndefined() {
			moduleErr = fmt.Errorf("missing sqlite3InitModule")
			return
		}
		sqlite, err := callAsync(js.Global(), "sqlite3InitModule")
		if err != nil {
			moduleErr = fmt.Errorf("failed to initialize sqlite3: %w", err)
			return
		}
		if sqlite.IsUndefined() || sqlite.IsNull() {
			moduleErr = fmt.Errorf("failed to initialize sqlite3: no module returned")
			return
		}
		moduleValue = sqlite
	})
	return moduleValue, moduleErr
}

// Init attaches the Worker's SQLite module to this adapter.
func (b *APIOO) Init() error {
	if !b.sqlite.IsNull() && !b.sqlite.IsUndefined() {
		return nil
	}
	sqlite, err := sqliteModule()
	if err != nil {
		return err
	}
	b.sqlite = sqlite
	return nil
}

// Open opens a database. When unlockASAP is set, the OPFS VFS is told to
// release its synchronous access handle after each operation (the
// SQLite "opfs-unlock-asap" URI flag) instead of holding it until the VFS is
// idle, so a page reload cannot race a held handle.
func (b *APIOO) Open(path, vfs string) (string, error) {
	b.mu.Lock()
	defer b.mu.Unlock()

	if err := b.Init(); err != nil {
		return "", err
	}

	if !b.database.IsNull() && !b.database.IsUndefined() {
		return "opfs", nil
	}

	opfsDb := b.sqlite.Get("oo1").Get("OpfsDb")
	if opfsDb.IsUndefined() {
		return "", fmt.Errorf("OPFS is not supported")
	}

	name := path
	if b.unlockASAP {
		separator := "?"
		if strings.Contains(name, "?") {
			separator = "&"
		}
		if !strings.HasPrefix(name, "file:") {
			name = "file:" + name
		}
		name += separator + "opfs-unlock-asap=1"
	}

	db, err := jsNew(opfsDb, name, "c")
	if err != nil {
		return "", fmt.Errorf("failed to open database: %w", err)
	}
	if db.IsNull() || db.IsUndefined() {
		return "", fmt.Errorf("failed to create database")
	}
	b.database = db
	return "opfs", nil
}

// Exec executes a SQL statement.
func (b *APIOO) Exec(sqlStr string, params []any) (rowsAffected int, lastInsertId int, err error) {
	b.mu.Lock()
	defer b.mu.Unlock()

	if b.database.IsUndefined() || b.database.IsNull() {
		return 0, 0, fmt.Errorf("missing database")
	}

	beforeChanges, err := b.changes()
	if err != nil {
		return 0, 0, err
	}

	// With no bound parameters, run the statement(s) through the OO exec(),
	// which executes every statement in the string. The prepare/step path
	// below compiles only the first statement, so multi-statement DDL
	// (schema migrations such as "CREATE TABLE ...; CREATE INDEX ...") would
	// otherwise silently drop everything after the first semicolon.
	if len(params) == 0 {
		if _, err := jsCall(b.database, "exec", map[string]any{"sql": sqlStr}); err != nil {
			return 0, 0, fmt.Errorf("sqlite exec failed: %w", err)
		}
	} else {
		stmt, err := b.prepare(sqlStr)
		if err != nil {
			return 0, 0, fmt.Errorf("sqlite exec failed: %w", err)
		}
		defer finalize(stmt)

		if err := bindParams(stmt, params); err != nil {
			return 0, 0, fmt.Errorf("sqlite exec failed: %w", err)
		}
		for {
			more, err := step(stmt)
			if err != nil {
				return 0, 0, fmt.Errorf("sqlite exec failed: %w", err)
			}
			if !more {
				break
			}
		}
	}

	afterChanges, err := b.changes()
	if err != nil {
		return 0, 0, err
	}
	lastInsertId, err = b.lastInsertRowID()
	if err != nil {
		return 0, 0, err
	}
	return afterChanges - beforeChanges, lastInsertId, nil
}

// Query executes a query and returns results.
func (b *APIOO) Query(sqlStr string, params []any) (columns []string, rows [][]any, err error) {
	b.mu.Lock()
	defer b.mu.Unlock()

	if b.database.IsUndefined() || b.database.IsNull() {
		return nil, nil, fmt.Errorf("missing database")
	}

	stmt, err := b.prepare(sqlStr)
	if err != nil {
		return nil, nil, fmt.Errorf("sqlite query failed: %w", err)
	}
	defer finalize(stmt)

	if err := bindParams(stmt, params); err != nil {
		return nil, nil, fmt.Errorf("sqlite query failed: %w", err)
	}

	columns, err = readColumnNames(stmt)
	if err != nil {
		return nil, nil, fmt.Errorf("sqlite query failed: %w", err)
	}

	for {
		more, err := step(stmt)
		if err != nil {
			return nil, nil, fmt.Errorf("sqlite query failed: %w", err)
		}
		if !more {
			break
		}
		rowJS, err := jsCall(stmt, "get", js.Global().Get("Array").New())
		if err != nil {
			return nil, nil, fmt.Errorf("sqlite query failed: %w", err)
		}
		row := make([]any, rowJS.Length())
		for j := 0; j < rowJS.Length(); j++ {
			row[j] = normalizeResultValue(rowJS.Index(j))
		}
		rows = append(rows, row)
	}

	return columns, rows, nil
}

// Begin starts a transaction.
func (b *APIOO) Begin() error {
	b.mu.Lock()
	defer b.mu.Unlock()

	if _, err := jsCall(b.database, "exec", map[string]any{"sql": "BEGIN IMMEDIATE;"}); err != nil {
		return fmt.Errorf("sqlite begin failed: %w", err)
	}
	return nil
}

// Commit commits a transaction.
func (b *APIOO) Commit() error {
	b.mu.Lock()
	defer b.mu.Unlock()

	if _, err := jsCall(b.database, "exec", map[string]any{"sql": "COMMIT;"}); err != nil {
		return fmt.Errorf("sqlite commit failed: %w", err)
	}
	return nil
}

// Rollback rolls back a transaction.
func (b *APIOO) Rollback() error {
	b.mu.Lock()
	defer b.mu.Unlock()

	if _, err := jsCall(b.database, "exec", map[string]any{"sql": "ROLLBACK;"}); err != nil {
		return fmt.Errorf("sqlite rollback failed: %w", err)
	}
	return nil
}

// Close closes the database connection.
func (b *APIOO) Close() error {
	b.mu.Lock()
	defer b.mu.Unlock()

	if b.database.IsUndefined() || b.database.IsNull() {
		return nil
	}
	if _, err := jsCall(b.database, "close"); err != nil {
		return fmt.Errorf("sqlite close failed: %w", err)
	}
	return nil
}

// --- statement helpers ---

func (b *APIOO) prepare(sqlStr string) (js.Value, error) {
	stmt, err := jsCall(b.database, "prepare", sqlStr)
	if err != nil {
		return js.Undefined(), err
	}
	if stmt.IsUndefined() || stmt.IsNull() {
		return js.Undefined(), fmt.Errorf("prepare returned no statement")
	}
	return stmt, nil
}

// finalize releases a prepared statement; its own error is not actionable.
func finalize(stmt js.Value) {
	if stmt.IsUndefined() || stmt.IsNull() {
		return
	}
	_, _ = jsCall(stmt, "finalize")
}

func bindParams(stmt js.Value, params []any) error {
	jsParams, err := normalizeParams(stmt, params)
	if err != nil {
		return err
	}
	if jsParams.IsUndefined() {
		return nil
	}
	_, err = jsCall(stmt, "bind", jsParams)
	return err
}

func step(stmt js.Value) (bool, error) {
	v, err := jsCall(stmt, "step")
	if err != nil {
		return false, err
	}
	return boolValue(v), nil
}

func (b *APIOO) changes() (int, error) {
	v, err := jsCall(b.database, "changes", true)
	if err != nil {
		return 0, fmt.Errorf("sqlite changes failed: %w", err)
	}
	return intValue(v), nil
}

// --- helpers ported from upstream sqlite-worker.js ---

var numericParamRE = regexp.MustCompile(`^[:@$?]([1-9][0-9]*)$`)

func numericParamIndex(name string) int {
	m := numericParamRE.FindStringSubmatch(name)
	if m == nil {
		return 0
	}
	n, err := strconv.Atoi(m[1])
	if err != nil {
		return 0
	}
	return n
}

func normalizeParams(stmt js.Value, params []any) (js.Value, error) {
	if len(params) == 0 {
		return js.Undefined(), nil
	}

	// remap positional params: each SQLite bind slot i (1..parameterCount)
	// receives params[numericIndex($N)-1] when named $N, otherwise
	// params[i-1]. Without this, SQLite's array-bind ties params to slots
	// by textual order-of-first-appearance, mis-binding $N that appear out
	// of order (e.g. UPDATE ... SET col=$3 WHERE k=$1).
	paramCount := 0
	if pc := stmt.Get("parameterCount"); !pc.IsUndefined() {
		paramCount = intValue(pc)
	} else {
		// Methods/getters aren't canonical in oo1; fall back to integer read.
		v, err := jsCall(stmt, "getParameterCount")
		if err != nil {
			return js.Undefined(), err
		}
		paramCount = intValue(v)
	}

	normalized := make([]any, 0, paramCount)
	used := make(map[int]bool, len(params))

	for i := 1; i <= paramCount; i++ {
		bindName := ""
		name, err := jsCall(stmt, "getParamName", i)
		if err != nil {
			return js.Undefined(), err
		}
		if !name.IsUndefined() && !name.IsNull() {
			bindName = stringValue(name)
		}

		var idx int
		if n := numericParamIndex(bindName); n > 0 {
			idx = n - 1
		} else {
			idx = i - 1
		}

		if idx < 0 || idx >= len(params) {
			return js.Undefined(), fmt.Errorf("missing SQL parameter for %s", bindName)
		}
		normalized = append(normalized, params[idx])
		used[idx] = true
	}

	for i := range params {
		if !used[i] {
			return js.Undefined(), fmt.Errorf("unused SQL parameter at index %d", i+1)
		}
	}

	// pack into a JS array
	arr := js.Global().Get("Array").New(len(normalized))
	for i, v := range normalized {
		arr.SetIndex(i, toJSValue(v))
	}
	return arr, nil
}

func readColumnNames(stmt js.Value) ([]string, error) {
	colCount := 0
	if cc := stmt.Get("columnCount"); !cc.IsUndefined() {
		colCount = intValue(cc)
	} else {
		v, err := jsCall(stmt, "getColumnCount")
		if err != nil {
			return nil, err
		}
		colCount = intValue(v)
	}
	if colCount <= 0 {
		return []string{}, nil
	}
	colArr, err := jsCall(stmt, "getColumnNames", js.Global().Get("Array").New())
	if err != nil {
		return nil, err
	}
	out := make([]string, colArr.Length())
	for i := 0; i < colArr.Length(); i++ {
		out[i] = stringValue(colArr.Index(i))
	}
	return out, nil
}

func (b *APIOO) lastInsertRowID() (int, error) {
	stmt, err := b.prepare("SELECT last_insert_rowid() AS id;")
	if err != nil {
		return 0, fmt.Errorf("sqlite last insert id failed: %w", err)
	}
	defer finalize(stmt)
	more, err := step(stmt)
	if err != nil {
		return 0, fmt.Errorf("sqlite last insert id failed: %w", err)
	}
	if !more {
		return 0, nil
	}
	v, err := jsCall(stmt, "get", 0)
	if err != nil {
		return 0, fmt.Errorf("sqlite last insert id failed: %w", err)
	}
	return intValue(v), nil
}

func normalizeResultValue(val js.Value) any {
	if val.IsNull() {
		return nil
	}
	switch val.Type() {
	case js.TypeNumber:
		num := val.Float()
		if num == float64(int64(num)) {
			return int64(num)
		}
		return num
	case js.TypeString:
		return val.String()
	case js.TypeBoolean:
		return val.Bool()
	case js.TypeObject:
		// Uint8Array -> []byte (BLOB)
		c := val.Get("constructor")
		if !c.IsUndefined() && stringValue(c.Get("name")) == "Uint8Array" {
			out := make([]byte, val.Length())
			js.CopyBytesToGo(out, val)
			return out
		}
		return val.String()
	default:
		return val.String()
	}
}
