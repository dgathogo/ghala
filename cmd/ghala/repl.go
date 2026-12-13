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
	"unicode"
	"unicode/utf8"

	"ghala.dev"
)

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

	sigCh := make(chan os.Signal, 1)
	signal.Notify(sigCh, os.Interrupt)
	defer signal.Stop(sigCh)

	var inExec atomic.Bool
	notifyCh := make(chan struct{}, 1)
	doneSig := make(chan struct{})
	defer close(doneSig)
	go func() {
		for {
			select {
			case <-sigCh:
				if inExec.Load() {
					select {
					case notifyCh <- struct{}{}:
					default:
					}
				}
			case <-doneSig:
				return
			}
		}
	}()

	return runREPLLoopWithState(ctx, cf.dbPath, opts, cf.format, stdin, stdout, stderr, notifyCh, &inExec)
}

func runREPLLoop(
	ctx context.Context,
	dbPath string,
	opts []ghala.Option,
	initialFormat string,
	stdin io.Reader,
	stdout, stderr io.Writer,
	notifyCh <-chan struct{},
) error {
	return runREPLLoopWithState(ctx, dbPath, opts, initialFormat, stdin, stdout, stderr, notifyCh, nil)
}

func runREPLLoopWithState(
	ctx context.Context,
	dbPath string,
	opts []ghala.Option,
	initialFormat string,
	stdin io.Reader,
	stdout, stderr io.Writer,
	notifyCh <-chan struct{},
	inExec *atomic.Bool,
) error {
	if err := validateAllowedFormat(initialFormat, queryFormats); err != nil {
		return err
	}
	db, err := openDB(ctx, dbPath, opts)
	if err != nil {
		return err
	}
	defer func() { _ = db.Close() }()

	session := db.NewSession()
	defer func() { _ = session.Close() }()

	mode := initialFormat
	scanner := bufio.NewScanner(stdin)
	scanner.Buffer(make([]byte, 0, 4096), 4*1024*1024)
	var pending strings.Builder

	for scanner.Scan() {
		line := scanner.Text()
		trimmed := strings.TrimSpace(line)

		if pending.Len() == 0 {
			if trimmed == "" || strings.HasPrefix(trimmed, "#") {
				continue
			}
			if strings.HasPrefix(trimmed, ".") {
				quit, derr := handleDotCommand(ctx, db, trimmed, &mode, stdout)
				if derr != nil {
					_, _ = fmt.Fprintf(stderr, "error: %v\n", derr)
				}
				if quit {
					return nil
				}
				continue
			}
		}

		if pending.Len() > 0 {
			pending.WriteByte('\n')
		}
		pending.WriteString(line)

		if endsWithStatementSemicolon(pending.String()) {
			stmtText := strings.TrimSpace(pending.String())
			pending.Reset()
			execREPLStatement(ctx, session, stmtText, mode, stdout, stderr, notifyCh, inExec)
		}
	}
	if err := scanner.Err(); err != nil {
		return err
	}
	if rem := strings.TrimSpace(pending.String()); rem != "" {
		execREPLStatement(ctx, session, rem, mode, stdout, stderr, notifyCh, inExec)
	}
	return nil
}

func handleDotCommand(
	ctx context.Context,
	db *ghala.DB,
	cmdLine string,
	mode *string,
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
  .help              Show this help message
  .tables            List tables and views
  .schema            Print database schema DDL
  .mode <fmt>        Set output format (table, csv, json, jsonl)
  .stats             Print live pager and plan-cache stats
  .verify            Run structural page verification
  .quit / .exit      Exit REPL`)
		return false, err
	case ".mode":
		if len(fields) != 2 {
			return false, fmt.Errorf("current mode is %q; usage: .mode <table|csv|json|jsonl>", *mode)
		}
		if err := validateAllowedFormat(fields[1], queryFormats); err != nil {
			return false, err
		}
		*mode = fields[1]
		_, err = fmt.Fprintf(stdout, "output mode set to %s\n", *mode)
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
		return false, writeRows(rows, *mode, stdout)
	case ".stats":
		return false, printStats(db.Stats(), *mode, stdout)
	case ".verify":
		rep, verr := db.Verify(ctx)
		if verr != nil {
			return false, verr
		}
		return false, printVerifyReport(rep, *mode, stdout)
	default:
		return false, fmt.Errorf("unknown command %q (type .help)", fields[0])
	}
}

func execREPLStatement(
	ctx context.Context,
	session *ghala.Session,
	stmtText, mode string,
	stdout, stderr io.Writer,
	notifyCh <-chan struct{},
	inExec *atomic.Bool,
) {
	if inExec != nil {
		inExec.Store(true)
	}
	execCtx, cancel := context.WithCancel(ctx)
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
		if inExec != nil {
			inExec.Store(false)
			select {
			case <-notifyCh:
			default:
			}
		}
		close(done)
		cancel()
	}()

	rows, res, err := session.Execute(execCtx, stmtText)
	if err != nil {
		if errors.Is(err, context.Canceled) && ctx.Err() == nil {
			_, _ = fmt.Fprintln(stderr, "interrupted: statement canceled")
			return
		}
		_, _ = fmt.Fprintf(stderr, "error: %v\n", err)
		return
	}
	if rows != nil {
		defer func() { _ = rows.Close() }()
		if werr := writeRows(rows, mode, stdout); werr != nil {
			if errors.Is(werr, context.Canceled) && ctx.Err() == nil {
				_, _ = fmt.Fprintln(stderr, "interrupted: statement canceled")
				return
			}
			_, _ = fmt.Fprintf(stderr, "error: %v\n", werr)
		}
		return
	}
	if res.RowsAffected > 0 || res.LastInsertID > 0 {
		_, _ = fmt.Fprintf(stdout, "rows_affected=%d last_insert_id=%d\n", res.RowsAffected, res.LastInsertID)
	}
}

func endsWithStatementSemicolon(s string) bool {
	lastSig := byte(0)

	for i := 0; i < len(s); i++ {
		c := s[i]
		switch c {
		case '\'', '"':
			raw := isRawStringPrefix(s, i)
			nextIdx := skipPRQLString(s, i, c, raw)
			lastSig = c
			i = nextIdx - 1
		case '`':
			end := strings.IndexByte(s[i+1:], '`')
			lastSig = '`'
			if end < 0 {
				return false
			}
			i += end + 1
		case '#':
			nl := strings.IndexByte(s[i:], '\n')
			if nl < 0 {
				return lastSig == ';'
			}
			i += nl
		case ' ', '\t', '\r', '\n':
		default:
			lastSig = c
		}
	}
	return lastSig == ';'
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

func skipPRQLString(s string, start int, quote byte, raw bool) int {
	delim := countRunBytes(s, start, quote)
	if delim%2 == 0 {
		delim = 1
	}
	i := start + delim
	for i < len(s) {
		c := s[i]
		if raw && (c == '\n' || c == '\r') {
			return i + 1
		}
		if c == quote && countRunBytes(s, i, quote) >= delim {
			return i + delim
		}
		if !raw && c == '\\' {
			i++
			if i >= len(s) {
				return len(s)
			}
		}
		i++
	}
	return len(s)
}
