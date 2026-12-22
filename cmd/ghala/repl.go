package main

import (
	"bufio"
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"os/signal"
	"strings"
	"sync/atomic"
	"time"
	"unicode"
	"unicode/utf8"

	"ghala.dev"
)

const maxREPLPendingBytes = 1 << 20 // 1 MiB, matching PRQL MaxQueryBytes

func runREPL(ctx context.Context, args []string, stdin io.Reader, stdout, stderr io.Writer) error {
	fs, cf := newFlagSet("repl", queryFormats, false, stderr)
	opts, rest, err := parseCommonFlags(fs, cf, args, false, stdin, stdinAlways)
	if err != nil {
		return err
	}
	if len(rest) > 0 {
		return fmt.Errorf("unexpected positional arguments: %v", rest)
	}
	if stdin == nil {
		return errors.New("no stdin reader provided for repl")
	}

	loopCtx, loopCancel := context.WithCancel(ctx)
	defer loopCancel()

	sigCh := make(chan os.Signal, 2)
	signal.Notify(sigCh, shutdownSignals()...)
	defer signal.Stop(sigCh)

	var activeCancel atomic.Pointer[context.CancelFunc]
	doneSig := make(chan struct{})
	defer close(doneSig)
	go func() {
		for {
			select {
			case sig := <-sigCh:
				if sig == os.Interrupt {
					if fn := activeCancel.Load(); fn != nil {
						(*fn)()
					}
					continue
				}
				// Stop catching signals so a second SIGTERM terminates immediately
				// even if blocked in stdin.Read, while active work rolls back cleanly.
				signal.Stop(sigCh)
				loopCancel()
				if fn := activeCancel.Load(); fn != nil {
					(*fn)()
				}
				return
			case <-doneSig:
				return
			}
		}
	}()

	return runREPLLoopWithCancel(
		loopCtx, cf.dbPath, opts, cf.format, stdin, stdout, stderr, nil, &activeCancel, isTTY(stdin),
	)
}

func isTTY(r io.Reader) bool {
	f, ok := r.(*os.File)
	if !ok || f == nil {
		return false
	}
	info, err := f.Stat()
	if err != nil {
		return false
	}
	return info.Mode()&os.ModeCharDevice != 0
}

type replState struct {
	mode        string
	timer       bool
	interactive bool
}

func runREPLLoopWithCancel(
	ctx context.Context,
	dbPath string,
	opts []ghala.Option,
	initialFormat string,
	stdin io.Reader,
	stdout, stderr io.Writer,
	notifyCh <-chan struct{},
	activeCancel *atomic.Pointer[context.CancelFunc],
	interactive bool,
) (retErr error) {
	if err := validateAllowedFormat(initialFormat, queryFormats); err != nil {
		return err
	}
	db, err := openDB(ctx, dbPath, opts)
	if err != nil {
		if errors.Is(err, ghala.ErrLocked) {
			return fmt.Errorf(
				"%w (hint: pass --read-only to inspect without a write lock, or increase --busy-timeout)",
				err,
			)
		}
		return err
	}
	defer closeDB(db, &retErr)

	session := db.NewSession()
	defer func() { _ = session.Close() }()

	state := &replState{
		mode:        initialFormat,
		interactive: interactive,
	}
	scanner := bufio.NewScanner(stdin)
	scanner.Buffer(make([]byte, 0, 4096), 4*1024*1024)
	var pending strings.Builder
	var lineScan replLineScanner

	for {
		if err := ctx.Err(); err != nil {
			return err
		}
		if state.interactive {
			if pending.Len() == 0 {
				_, _ = io.WriteString(stdout, "ghala> ")
			} else {
				_, _ = io.WriteString(stdout, "  ...> ")
			}
		}
		if !scanner.Scan() {
			break
		}
		if err := ctx.Err(); err != nil {
			return err
		}
		line := scanner.Text()
		trimmed := strings.TrimSpace(line)

		if pending.Len() == 0 {
			if trimmed == "" || strings.HasPrefix(trimmed, "#") {
				continue
			}
			if strings.HasPrefix(trimmed, ".") {
				var quit bool
				derr := withREPLInterrupt(ctx, activeCancel, notifyCh, func(cmdCtx context.Context) error {
					var herr error
					quit, herr = handleDotCommand(cmdCtx, db, session, trimmed, state, stdout)
					return herr
				})
				if derr != nil {
					if errors.Is(derr, context.Canceled) && ctx.Err() == nil {
						_, _ = fmt.Fprintln(stderr, "interrupted: command canceled")
					} else {
						_, _ = fmt.Fprintf(stderr, "error: %v\n", derr)
					}
				}
				if quit {
					return nil
				}
				continue
			}
		}

		extra := len(line)
		if pending.Len() > 0 {
			extra++
		}
		if pending.Len()+extra > maxREPLPendingBytes {
			pending.Reset()
			lineScan = replLineScanner{}
			_, _ = fmt.Fprintf(stderr, "error: statement exceeds maximum size of %d bytes\n", maxREPLPendingBytes)
			continue
		}
		if pending.Len() > 0 {
			pending.WriteByte('\n')
		}
		pending.WriteString(line)

		if lineScan.feedLine(line) {
			stmtText := strings.TrimSpace(pending.String())
			pending.Reset()
			lineScan = replLineScanner{}
			execREPLStatement(ctx, session, stmtText, state, stdout, stderr, notifyCh, activeCancel)
		}
	}
	if state.interactive {
		_, _ = io.WriteString(stdout, "\n")
	}
	if err := scanner.Err(); err != nil {
		return err
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	if rem := strings.TrimSpace(pending.String()); rem != "" {
		execREPLStatement(ctx, session, rem, state, stdout, stderr, notifyCh, activeCancel)
	}
	return nil
}

func withREPLInterrupt(
	ctx context.Context,
	activeCancel *atomic.Pointer[context.CancelFunc],
	notifyCh <-chan struct{},
	fn func(execCtx context.Context) error,
) error {
	execCtx, cancel := context.WithCancel(ctx)
	if activeCancel != nil {
		activeCancel.Store(&cancel)
		defer activeCancel.Store(nil)
	}
	done := make(chan struct{})
	if notifyCh != nil {
		// Drain any pending pre-signal synchronously so cancellation is deterministic.
		select {
		case <-notifyCh:
			cancel()
		default:
		}
		go func() {
			select {
			case <-notifyCh:
				cancel()
			case <-done:
			}
		}()
	}
	defer func() {
		close(done)
		cancel()
	}()
	return fn(execCtx)
}

func handleDotCommand(
	ctx context.Context,
	db *ghala.DB,
	session *ghala.Session,
	cmdLine string,
	state *replState,
	stdout io.Writer,
) (quit bool, err error) {
	fields := strings.Fields(cmdLine)
	if len(fields) == 0 {
		return false, nil
	}
	switch fields[0] {
	case ".quit", ".exit":
		return true, nil
	case ".help":
		_, err = fmt.Fprintln(stdout, `REPL commands:
  .help                    Show this help message
  .tables                  List tables and views
  .schema                  Print database schema DDL
  .mode <fmt>              Set output format (table, csv, json, jsonl)
  .timer [on|off]          Toggle or show statement execution timer
  .explain [analyze] <q>   Show query plan (with optional execution metrics)
  .examples                Show sample PRQL DDL and query pipelines
  .stats                   Print live pager and plan-cache stats
  .verify                  Run structural page verification
  .quit / .exit            Exit REPL`)
		return false, err
	case ".examples":
		_, err = fmt.Fprintln(stdout, `Examples:
  create table items { id = int primary_key, name = text not_null, price = float };
  insert items [{ id = 1, name = "widget", price = 9.5 }];
  from items | filter price >= 5.0 | sort { -id } | select { id, name };
  from items | filter id == 1 | update { price = 10.0 } | returning { id, price };`)
		return false, err
	case ".timer":
		switch len(fields) {
		case 1:
			label := "off"
			if state.timer {
				label = "on"
			}
			_, err = fmt.Fprintf(stdout, "timer is %s\n", label)
			return false, err
		case 2:
			switch strings.ToLower(fields[1]) {
			case "on":
				state.timer = true
			case "off":
				state.timer = false
			default:
				return false, errors.New("usage: .timer [on|off]")
			}
			_, err = fmt.Fprintf(stdout, "timer set to %s\n", strings.ToLower(fields[1]))
			return false, err
		default:
			return false, errors.New("usage: .timer [on|off]")
		}
	case ".explain":
		rest := strings.TrimSpace(strings.TrimPrefix(cmdLine, ".explain"))
		if rest == "" {
			return false, errors.New("usage: .explain [analyze] <prql-query>")
		}
		analyze := false
		if len(fields) > 1 && strings.EqualFold(fields[1], "analyze") {
			analyze = true
			rest = strings.TrimSpace(rest[len("analyze"):])
			if rest == "" {
				return false, errors.New("usage: .explain [analyze] <prql-query>")
			}
		}
		stmts, serr := ghala.SplitStatements(rest)
		if serr != nil {
			return false, serr
		}
		if len(stmts) == 0 {
			return false, errors.New("usage: .explain [analyze] <prql-query>")
		}
		if len(stmts) > 1 {
			return false, errors.New(".explain only accepts a single statement")
		}
		prepared := prepareExplainQuery(stmts[0], analyze)
		if prepared == "" {
			return false, errors.New("usage: .explain [analyze] <prql-query>")
		}
		rows, _, qerr := session.Execute(ctx, prepared)
		if qerr != nil {
			return false, qerr
		}
		if rows == nil {
			return false, errors.New(".explain requires a query that returns an explain plan")
		}
		defer func() { _ = rows.Close() }()
		if state.mode == "json" || state.mode == "jsonl" {
			return false, writeRows(rows, state.mode, stdout)
		}
		for rows.Next() {
			var plan string
			if serr := rows.Scan(&plan); serr != nil {
				return false, serr
			}
			if _, werr := fmt.Fprintln(stdout, plan); werr != nil {
				return false, werr
			}
		}
		return false, rows.Err()
	case ".mode":
		if len(fields) != 2 {
			return false, fmt.Errorf("current mode is %q; usage: .mode <table|csv|json|jsonl>", state.mode)
		}
		if err := validateAllowedFormat(fields[1], queryFormats); err != nil {
			return false, err
		}
		state.mode = fields[1]
		_, err = fmt.Fprintf(stdout, "output mode set to %s\n", state.mode)
		return false, err
	case ".schema":
		return false, db.DumpSchema(ctx, stdout)
	case ".tables":
		rows, qerr := db.Query(
			ctx,
			`from information_schema.tables | sort table_name | select { table_name, table_type, column_count }`,
		)
		if qerr != nil {
			return false, qerr
		}
		defer func() { _ = rows.Close() }()
		return false, writeRows(rows, state.mode, stdout)
	case ".stats":
		return false, printStats(db.Stats(), nil, false, state.mode, stdout)
	case ".verify":
		rep, verr := db.Verify(ctx)
		if verr != nil {
			return false, verr
		}
		return false, printVerifyReport(rep, true, state.mode, stdout)
	default:
		return false, fmt.Errorf("unknown command %q (type .help)", fields[0])
	}
}

func execREPLStatement(
	ctx context.Context,
	session *ghala.Session,
	stmtText string,
	state *replState,
	stdout, stderr io.Writer,
	notifyCh <-chan struct{},
	activeCancel *atomic.Pointer[context.CancelFunc],
) {
	start := time.Now()
	defer func() {
		if state.timer {
			_, _ = fmt.Fprintf(stderr, "Time: %s\n", time.Since(start).Round(time.Microsecond))
		}
	}()
	err := withREPLInterrupt(ctx, activeCancel, notifyCh, func(execCtx context.Context) error {
		rows, res, eerr := session.Execute(execCtx, stmtText)
		if eerr != nil {
			return eerr
		}
		if rows != nil {
			defer func() { _ = rows.Close() }()
			return writeRows(rows, state.mode, stdout)
		}
		if res.RowsAffected > 0 || res.LastInsertID > 0 {
			_, _ = fmt.Fprintf(stdout, "rows_affected=%d last_insert_id=%d\n", res.RowsAffected, res.LastInsertID)
		}
		return nil
	})
	if err != nil {
		if errors.Is(err, context.Canceled) && ctx.Err() == nil {
			_, _ = fmt.Fprintln(stderr, "interrupted: statement canceled")
			return
		}
		_, _ = fmt.Fprintf(stderr, "error: %v\n", err)
	}
}

// replLineScanner tracks PRQL statement-termination state incrementally across lines
// in O(len(line)) time per line.
type replLineScanner struct {
	quote      byte
	delim      int
	raw        bool
	inBacktick bool
	escaped    bool
	lastSig    byte
}

func (sc *replLineScanner) feedLine(line string) bool {
	i := 0
	for i < len(line) {
		if sc.inBacktick {
			end := strings.IndexByte(line[i:], '`')
			if end < 0 {
				return false
			}
			sc.inBacktick = false
			sc.lastSig = '`'
			i += end + 1
			continue
		}
		if sc.quote != 0 {
			if sc.raw && (line[i] == '\n' || line[i] == '\r') {
				sc.quote, sc.delim, sc.raw, sc.escaped = 0, 0, false, false
				i++
				continue
			}
			if !sc.raw && sc.escaped {
				sc.escaped = false
				i++
				continue
			}
			if !sc.raw && line[i] == '\\' {
				sc.escaped = true
				i++
				continue
			}
			if line[i] == sc.quote {
				run := countRunBytesUpTo(line, i, sc.quote, sc.delim)
				if run == sc.delim {
					i += sc.delim
					sc.quote, sc.delim, sc.raw, sc.escaped = 0, 0, false, false
					continue
				}
				i += run
				continue
			}
			i++
			continue
		}
		c := line[i]
		switch c {
		case '\'', '"':
			raw := isRawStringPrefix(line, i)
			delim := countRunBytes(line, i, c)
			if delim%2 == 0 {
				delim = 1
			}
			sc.quote = c
			sc.delim = delim
			sc.raw = raw
			sc.escaped = false
			sc.lastSig = c
			i += delim
		case '`':
			sc.lastSig = '`'
			end := strings.IndexByte(line[i+1:], '`')
			if end < 0 {
				sc.inBacktick = true
				return false
			}
			i += end + 2
		case '#':
			return sc.lastSig == ';'
		case ' ', '\t', '\r', '\n':
			i++
		default:
			sc.lastSig = c
			i++
		}
	}
	// A trailing backslash escapes the implicit newline between lines, never line N+1.
	sc.escaped = false
	if sc.raw {
		// Raw strings never span past a newline.
		sc.quote, sc.delim, sc.raw = 0, 0, false
	}
	return sc.quote == 0 && !sc.inBacktick && sc.lastSig == ';'
}

func isRawStringPrefix(s string, quoteIdx int) bool {
	if quoteIdx == 0 || s[quoteIdx-1] != 'r' {
		return false
	}
	if quoteIdx == 1 {
		return true
	}
	prev, _ := utf8.DecodeLastRuneInString(s[:quoteIdx-1])
	return !unicode.IsLetter(prev) && !unicode.IsDigit(prev) && prev != '_'
}

func countRunBytes(s string, idx int, target byte) int {
	n := 0
	for idx+n < len(s) && s[idx+n] == target {
		n++
	}
	return n
}

func countRunBytesUpTo(s string, idx int, target byte, limit int) int {
	n := 0
	for n < limit && idx+n < len(s) && s[idx+n] == target {
		n++
	}
	return n
}
