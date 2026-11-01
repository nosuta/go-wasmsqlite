//go:build js && wasm

package wasmsqlite

import (
	"database/sql"
	"errors"
	"fmt"
	"sync"
	"syscall/js"
	"time"
)

// The SQLite OO API signals a failed statement by throwing a JavaScript
// exception. syscall/js turns a thrown value into a Go panic, so the driver
// must catch it in JavaScript, not in Go: the TinyGo release worker builds with
// -panic=trap, where recover() never runs and a panic traps the whole wasm
// module (the worker dies silently and every RPC hangs).
//
// callHelperSource is installed once as a plain JavaScript function. It runs
// obj[method](...args) (or new obj(...args)) inside try/catch and reports the
// outcome as {ok, value} or {ok, error}.
const callHelperSource = `(function(obj, method, args, construct) {
	try {
		if (construct) {
			return { ok: true, value: Reflect.construct(obj, args) };
		}
		var fn = obj[method];
		if (typeof fn !== "function") {
			return { ok: false, error: "not a function: " + String(method) };
		}
		return { ok: true, value: fn.apply(obj, args) };
	} catch (e) {
		var msg;
		try {
			msg = (e !== null && e !== undefined && e.message !== undefined)
				? String(e.message)
				: String(e);
		} catch (_) {
			msg = "javascript exception";
		}
		return { ok: false, error: msg };
	}
})`

var (
	callHelperOnce sync.Once
	callHelperVal  js.Value
)

// callHelper returns the JavaScript try/catch wrapper, creating it on first
// use. Creating it needs the Function constructor, i.e. a page whose CSP allows
// it (no restrictive script-src without 'unsafe-eval'; godash's web output has
// no CSP).
func callHelper() js.Value {
	callHelperOnce.Do(func() {
		callHelperVal = js.Global().Get("Function").
			New("return " + callHelperSource).
			Invoke()
	})
	return callHelperVal
}

// jsCall calls obj[method](args...) and converts a JavaScript exception into a
// Go error instead of a panic.
func jsCall(obj js.Value, method string, args ...any) (js.Value, error) {
	return jsInvoke(obj, method, args, false)
}

// jsNew is jsCall for a constructor: new obj(...args).
func jsNew(ctor js.Value, args ...any) (js.Value, error) {
	return jsInvoke(ctor, "", args, true)
}

func jsInvoke(obj js.Value, method string, args []any, construct bool) (js.Value, error) {
	res := callHelper().Invoke(obj, method, js.ValueOf(args), construct)
	if !res.Get("ok").Bool() {
		return js.Undefined(), errors.New(res.Get("error").String())
	}
	return res.Get("value"), nil
}

// boolValue and intValue read a JavaScript result without panicking on an
// unexpected type.
func boolValue(v js.Value) bool {
	return v.Type() == js.TypeBoolean && v.Bool()
}

func intValue(v js.Value) int {
	if v.Type() == js.TypeNumber {
		return v.Int()
	}
	return 0
}

func stringValue(v js.Value) string {
	if v.Type() == js.TypeString {
		return v.String()
	}
	return ""
}

// callAsync invokes an async JavaScript function and waits for its promise. It
// never relies on recover: the promise handlers are ordinary js.Func values and
// the invocation itself goes through jsCall.
func callAsync(obj js.Value, method string, args ...any) (js.Value, error) {
	promise, err := jsCall(obj, method, args...)
	if err != nil {
		return js.Undefined(), err
	}
	if promise.IsUndefined() || promise.IsNull() {
		return js.Undefined(), fmt.Errorf("method did not return a promise")
	}

	done := make(chan struct {
		result js.Value
		err    error
	}, 1)

	then := js.FuncOf(func(this js.Value, args []js.Value) any {
		var result js.Value
		if len(args) > 0 {
			result = args[0]
		} else {
			result = js.Undefined()
		}

		// sqlite3InitModule resolves to the module object itself; other
		// thenables may resolve to {ok, error}.
		if !result.IsUndefined() && !result.IsNull() && !result.Get("ok").IsUndefined() {
			if !boolValue(result.Get("ok")) {
				msg := stringValue(result.Get("error"))
				if msg == "" {
					msg = "unknown error"
				}
				done <- struct {
					result js.Value
					err    error
				}{js.Undefined(), errors.New(msg)}
				return nil
			}
		}

		done <- struct {
			result js.Value
			err    error
		}{result, nil}
		return nil
	})
	defer then.Release()

	catch := js.FuncOf(func(this js.Value, args []js.Value) any {
		msg := "unknown error"
		if len(args) > 0 {
			reason := args[0]
			if !reason.IsUndefined() && !reason.IsNull() {
				if m := stringValue(reason.Get("message")); m != "" {
					msg = m
				} else if s := stringValue(reason); s != "" {
					msg = s
				}
			}
		}
		done <- struct {
			result js.Value
			err    error
		}{js.Undefined(), errors.New(msg)}
		return nil
	})
	defer catch.Release()

	next, err := jsCall(promise, "then", then)
	if err != nil {
		return js.Undefined(), fmt.Errorf("promise then: %w", err)
	}
	if _, err := jsCall(next, "catch", catch); err != nil {
		return js.Undefined(), fmt.Errorf("promise catch: %w", err)
	}

	result := <-done
	return result.result, result.err
}

// toJSValue safely converts a Go value to a JavaScript value, handling nil and special cases
func toJSValue(v any) js.Value {
	if v == nil {
		return js.Null()
	}

	// Handle common database types
	switch val := v.(type) {
	case bool, int, int8, int16, int32, int64, uint, uint8, uint16, uint32, uint64,
		float32, float64, string:
		// These types are handled directly by js.ValueOf
		return js.ValueOf(val)
	case []byte:
		// Convert byte slice to Uint8Array
		if len(val) == 0 {
			return js.Null()
		}
		uint8Array := js.Global().Get("Uint8Array").New(len(val))
		js.CopyBytesToJS(uint8Array, val)
		return uint8Array
	case time.Time:
		// Convert time to ISO string
		if val.IsZero() {
			return js.Null()
		}
		return js.ValueOf(val.Format(time.RFC3339))
	case *time.Time:
		// Handle pointer to time
		if val == nil || val.IsZero() {
			return js.Null()
		}
		return js.ValueOf(val.Format(time.RFC3339))
	case sql.NullString:
		if val.Valid {
			return js.ValueOf(val.String)
		}
		return js.Null()
	case sql.NullBool:
		if val.Valid {
			return js.ValueOf(val.Bool)
		}
		return js.Null()
	case sql.NullInt64:
		if val.Valid {
			return js.ValueOf(val.Int64)
		}
		return js.Null()
	case sql.NullFloat64:
		if val.Valid {
			return js.ValueOf(val.Float64)
		}
		return js.Null()
	case sql.NullTime:
		if val.Valid {
			return js.ValueOf(val.Time.Format(time.RFC3339))
		}
		return js.Null()
	default:
		// For any other type, try to convert it to a string
		// This prevents panics but may not be ideal for all types
		// Use fmt.Sprint as a fallback
		return js.ValueOf(fmt.Sprintf("%v", val))
	}
}
