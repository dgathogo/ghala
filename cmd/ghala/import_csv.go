package main

import (
	"context"
	"encoding/csv"
	"errors"
	"flag"
	"fmt"
	"io"
	"strconv"
	"strings"
	"unicode/utf8"

	"ghala.dev"
)

type importCSVConfig struct {
	commitEvery   int
	delim         rune
	nullString    string
	hasNullString bool
	createTable   bool
}

func runImportCSV(ctx context.Context, args []string, stdin io.Reader, stdout, stderr io.Writer) (retErr error) {
	fs, cf := newFlagSet("import-csv", nil, false, stderr)
	var tableName string
	var noHeader bool
	var delimRaw string
	csvCfg := importCSVConfig{createTable: true}
	fs.StringVar(&tableName, "table", "", "target table name")
	fs.BoolVar(&noHeader, "no-header", false, "CSV has no header row (generates col_1..col_N)")
	fs.IntVar(&csvCfg.commitEvery, "commit-every", 0, "rows per commit transaction (0 = single atomic transaction)")
	fs.StringVar(&delimRaw, "delimiter", ",", `single-character field delimiter (supports \t for tab)`)
	fs.StringVar(
		&csvCfg.nullString,
		"null-string",
		"",
		"field value treated as NULL (omit to keep empty fields as empty text)",
	)
	fs.BoolVar(&csvCfg.createTable, "create", true, "create target table with text columns if it does not exist")
	opts, rest, err := parseCommonFlags(fs, cf, args, false, stdin, stdinIfMissingOrDash)
	if err != nil {
		return err
	}
	tableName = strings.TrimSpace(tableName)
	if tableName == "" {
		return errors.New("missing required --table flag")
	}
	if csvCfg.commitEvery < 0 {
		return fmt.Errorf("negative --commit-every %d", csvCfg.commitEvery)
	}
	delim, err := parseCSVDelimiter(delimRaw)
	if err != nil {
		return err
	}
	csvCfg.delim = delim
	fs.Visit(func(f *flag.Flag) {
		if f.Name == "null-string" {
			csvCfg.hasNullString = true
		}
	})

	r := stdin
	if len(rest) == 1 && rest[0] != "-" {
		f, oerr := openCLIInputFile(rest[0])
		if oerr != nil {
			return oerr
		}
		defer func() { _ = f.Close() }()
		r = f
	} else if len(rest) > 1 {
		return fmt.Errorf("unexpected positional arguments: %v", rest)
	}
	if r == nil {
		return errors.New("no CSV input provided")
	}

	cr := csv.NewReader(r)
	cr.Comma = csvCfg.delim
	firstRow, err := cr.Read()
	if err != nil {
		if errors.Is(err, io.EOF) {
			return errors.New("CSV input is empty")
		}
		return err
	}
	headers, firstData := resolveCSVHeaders(firstRow, noHeader)

	quotedTable, quotedCols, err := validateAndQuoteCSVIdents(tableName, headers)
	if err != nil {
		return err
	}

	db, err := openDB(ctx, cf.dbPath, opts)
	if err != nil {
		return err
	}
	defer closeDB(db, &retErr)

	inserted, err := importCSVRows(ctx, db, quotedTable, quotedCols, firstData, cr, csvCfg)
	if err != nil {
		if inserted > 0 {
			return fmt.Errorf("%w (committed %d rows before error)", err, inserted)
		}
		return err
	}
	_, err = fmt.Fprintf(stdout, "imported %d rows into %s\n", inserted, tableName)
	return err
}

func parseCSVDelimiter(raw string) (rune, error) {
	if raw == `\t` {
		return '\t', nil
	}
	r, size := utf8.DecodeRuneInString(raw)
	if raw == "" || r == 0 || r == utf8.RuneError || size != len(raw) || r == '\r' || r == '\n' || r == '"' {
		return 0, fmt.Errorf("invalid --delimiter %q: must be a single valid character or \\t", raw)
	}
	return r, nil
}

func resolveCSVHeaders(firstRow []string, noHeader bool) (headers, firstData []string) {
	if !noHeader {
		headers = make([]string, len(firstRow))
		for i, col := range firstRow {
			col = strings.TrimSpace(col)
			if col == "" {
				col = "col_" + strconv.Itoa(i+1)
			}
			headers[i] = col
		}
		return headers, nil
	}
	headers = make([]string, len(firstRow))
	for i := range firstRow {
		headers[i] = "col_" + strconv.Itoa(i+1)
	}
	return headers, firstRow
}

func validateAndQuoteCSVIdents(tableName string, headers []string) (string, []string, error) {
	quotedTable, err := formatPRQLIdent(tableName)
	if err != nil {
		return "", nil, fmt.Errorf("invalid table name: %w", err)
	}
	quotedCols := make([]string, len(headers))
	for i, h := range headers {
		quotedCols[i], err = formatPRQLIdent(h)
		if err != nil {
			return "", nil, fmt.Errorf("invalid CSV column header %d: %w", i+1, err)
		}
	}
	return quotedTable, quotedCols, nil
}

func importCSVRows(
	ctx context.Context,
	db *ghala.DB,
	quotedTable string,
	quotedCols []string,
	firstData []string,
	cr *csv.Reader,
	cfg importCSVConfig,
) (int64, error) {
	var createDDL string
	if cfg.createTable {
		colDefs := make([]string, len(quotedCols))
		for i, qc := range quotedCols {
			colDefs[i] = qc + " = text"
		}
		createDDL = fmt.Sprintf("create table if not exists %s { %s }", quotedTable, strings.Join(colDefs, ", "))
	}

	batchRows := max(1, min(importCSVMaxRows, 500/max(1, len(quotedCols))))
	if cfg.commitEvery == 0 {
		var stagedInserted int64
		err := db.Update(ctx, func(tx *ghala.WriteTx) error {
			if createDDL != "" {
				if _, err := tx.Exec(ctx, createDDL); err != nil {
					return err
				}
			}
			batch := make([][]string, 0, batchRows)
			if err := readCSVRecords(ctx, cr, firstData, len(quotedCols), func(rec []string) error {
				batch = append(batch, rec)
				if len(batch) < batchRows {
					return nil
				}
				n, berr := flushCSVBatch(ctx, tx, quotedTable, quotedCols, batch, cfg)
				if berr != nil {
					return berr
				}
				stagedInserted += n
				batch = batch[:0]
				return nil
			}); err != nil {
				return err
			}
			if len(batch) > 0 {
				n, berr := flushCSVBatch(ctx, tx, quotedTable, quotedCols, batch, cfg)
				if berr != nil {
					return berr
				}
				stagedInserted += n
			}
			return nil
		})
		if err != nil {
			return 0, err
		}
		return stagedInserted, nil
	}

	var (
		inserted  int64
		created   = createDDL == ""
		eof       = false
		usedFirst = false
	)
	batch := make([][]string, 0, batchRows)
	for !eof {
		if err := ctx.Err(); err != nil {
			return inserted, err
		}
		var chunkRows int64
		var chunkInserted int64
		needCreate := !created
		err := db.Update(ctx, func(tx *ghala.WriteTx) error {
			if needCreate {
				if _, derr := tx.Exec(ctx, createDDL); derr != nil {
					return derr
				}
			}
			for chunkRows < int64(cfg.commitEvery) {
				if err := ctx.Err(); err != nil {
					return err
				}
				var rec []string
				if firstData != nil && !usedFirst {
					rec = firstData
					usedFirst = true
				} else {
					var rerr error
					rec, rerr = cr.Read()
					if rerr != nil {
						if errors.Is(rerr, io.EOF) {
							eof = true
							break
						}
						return rerr
					}
				}
				if len(rec) != len(quotedCols) {
					return fmt.Errorf("CSV row width %d does not match header count %d", len(rec), len(quotedCols))
				}
				batch = append(batch, rec)
				chunkRows++
				if len(batch) >= batchRows {
					n, berr := flushCSVBatch(ctx, tx, quotedTable, quotedCols, batch, cfg)
					if berr != nil {
						return berr
					}
					chunkInserted += n
					clear(batch)
					batch = batch[:0]
				}
			}
			if len(batch) > 0 {
				n, berr := flushCSVBatch(ctx, tx, quotedTable, quotedCols, batch, cfg)
				if berr != nil {
					return berr
				}
				chunkInserted += n
				clear(batch)
				batch = batch[:0]
			}
			return nil
		})
		clear(batch)
		batch = batch[:0]
		if err != nil {
			return inserted, err
		}
		created = true
		inserted += chunkInserted
	}
	return inserted, nil
}

func readCSVRecords(
	ctx context.Context,
	cr *csv.Reader,
	firstData []string,
	colCount int,
	onRow func([]string) error,
) error {
	if firstData != nil {
		if err := onRow(firstData); err != nil {
			return err
		}
	}
	for {
		if err := ctx.Err(); err != nil {
			return err
		}
		rec, err := cr.Read()
		if errors.Is(err, io.EOF) {
			return nil
		}
		if err != nil {
			return err
		}
		if len(rec) != colCount {
			return fmt.Errorf("CSV row width %d != header width %d", len(rec), colCount)
		}
		if err := onRow(rec); err != nil {
			return err
		}
	}
}

func flushCSVBatch(
	ctx context.Context,
	tx *ghala.WriteTx,
	quotedTable string,
	quotedCols []string,
	batch [][]string,
	cfg importCSVConfig,
) (int64, error) {
	var qb strings.Builder
	args := make([]any, 0, len(batch)*len(quotedCols))
	qb.WriteString("insert ")
	qb.WriteString(quotedTable)
	qb.WriteString(" [")
	paramIdx := 1
	for ri, row := range batch {
		if ri > 0 {
			qb.WriteString(", ")
		}
		qb.WriteString("{ ")
		for ci, col := range quotedCols {
			if ci > 0 {
				qb.WriteString(", ")
			}
			qb.WriteString(col)
			qb.WriteString(" = $")
			qb.WriteString(strconv.Itoa(paramIdx))
			if cfg.hasNullString && row[ci] == cfg.nullString {
				args = append(args, nil)
			} else {
				args = append(args, row[ci])
			}
			paramIdx++
		}
		qb.WriteString(" }")
	}
	qb.WriteByte(']')
	res, err := tx.Exec(ctx, qb.String(), args...)
	if err != nil {
		if errors.Is(err, ghala.ErrInvalidArgument) {
			return 0, fmt.Errorf(
				"%w (CSV values are imported as text; use 'create table ... from_csv' for typed columns)",
				err,
			)
		}
		return 0, err
	}
	return res.RowsAffected, nil
}

func formatPRQLIdent(name string) (string, error) {
	if name == "" {
		return "", errors.New("identifier cannot be empty")
	}
	if strings.ContainsRune(name, '`') {
		return "", fmt.Errorf("identifier %q cannot contain backticks", name)
	}
	return "`" + name + "`", nil
}
