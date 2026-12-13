package main

import (
	"bufio"
	"encoding/csv"
	"encoding/hex"
	"encoding/json/jsontext"
	"encoding/json/v2"
	"fmt"
	"io"
	"math"
	"slices"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"

	"ghala.dev"
)

const streamBatchSize = 100

func validateAllowedFormat(format string, allowed []string) error {
	if slices.Contains(allowed, format) {
		return nil
	}
	return fmt.Errorf("unsupported format %q (expected %s)", format, strings.Join(allowed, ", "))
}

func writeRows(rows *ghala.Rows, format string, w io.Writer) error {
	if err := validateAllowedFormat(format, []string{"table", "csv", "json", "jsonl"}); err != nil {
		return err
	}
	cols := rows.Columns()
	colTypes := rows.ColumnTypes()
	vals := make([]any, len(cols))
	ptrs := make([]any, len(cols))
	for i := range vals {
		ptrs[i] = &vals[i]
	}

	switch format {
	case "table":
		return writeRowsTable(rows, cols, colTypes, vals, ptrs, w)
	case "csv":
		return writeRowsCSV(rows, cols, colTypes, vals, ptrs, w)
	case "json":
		return writeRowsJSON(rows, cols, colTypes, vals, ptrs, w, false)
	case "jsonl":
		return writeRowsJSON(rows, cols, colTypes, vals, ptrs, w, true)
	default:
		return fmt.Errorf("unsupported format %q", format)
	}
}

func writeRowsTable(
	rows *ghala.Rows,
	cols []string,
	colTypes []ghala.ColumnType,
	vals []any,
	ptrs []any,
	w io.Writer,
) error {
	if len(cols) == 0 {
		for rows.Next() {
		}
		return rows.Err()
	}
	bw := bufio.NewWriter(w)
	maxWidths := make([]int, len(cols))
	for i, c := range cols {
		maxWidths[i] = utf8.RuneCountInString(c)
	}
	batch := make([][]string, 0, streamBatchSize)
	firstBatch := true

	for rows.Next() {
		if err := rows.Scan(ptrs...); err != nil {
			return err
		}
		rec := make([]string, len(cols))
		for i, v := range vals {
			rec[i] = formatTextCell(v, typeNameAt(colTypes, i), "NULL")
		}
		batch = append(batch, rec)
		if len(batch) >= streamBatchSize {
			if err := flushTableBatch(bw, cols, batch, maxWidths, firstBatch); err != nil {
				return err
			}
			firstBatch = false
			batch = batch[:0]
		}
	}
	if err := rows.Err(); err != nil {
		return err
	}
	if len(batch) > 0 || firstBatch {
		if err := flushTableBatch(bw, cols, batch, maxWidths, firstBatch); err != nil {
			return err
		}
	}
	return bw.Flush()
}

func flushTableBatch(
	bw *bufio.Writer,
	cols []string,
	batch [][]string,
	maxWidths []int,
	includeHeader bool,
) error {
	for _, rec := range batch {
		for i, cell := range rec {
			if w := utf8.RuneCountInString(cell); w > maxWidths[i] {
				maxWidths[i] = w
			}
		}
	}
	if includeHeader {
		if err := writeTableLine(bw, cols, maxWidths); err != nil {
			return err
		}
		seps := make([]string, len(cols))
		for i, wd := range maxWidths {
			seps[i] = strings.Repeat("-", max(1, wd))
		}
		if err := writeTableLine(bw, seps, maxWidths); err != nil {
			return err
		}
	}
	for _, rec := range batch {
		if err := writeTableLine(bw, rec, maxWidths); err != nil {
			return err
		}
	}
	return bw.Flush()
}

func writeTableLine(bw *bufio.Writer, cells []string, widths []int) error {
	for i, c := range cells {
		if i > 0 {
			if _, err := bw.WriteString(" | "); err != nil {
				return err
			}
		}
		if _, err := bw.WriteString(c); err != nil {
			return err
		}
		if pad := widths[i] - utf8.RuneCountInString(c); pad > 0 {
			if _, err := bw.WriteString(strings.Repeat(" ", pad)); err != nil {
				return err
			}
		}
	}
	return bw.WriteByte('\n')
}

func writeRowsCSV(
	rows *ghala.Rows,
	cols []string,
	colTypes []ghala.ColumnType,
	vals []any,
	ptrs []any,
	w io.Writer,
) error {
	cw := csv.NewWriter(w)
	if err := cw.Write(cols); err != nil {
		return err
	}
	rec := make([]string, len(cols))
	rowCount := 0
	for rows.Next() {
		if err := rows.Scan(ptrs...); err != nil {
			return err
		}
		for i, v := range vals {
			rec[i] = formatTextCell(v, typeNameAt(colTypes, i), "")
		}
		if err := cw.Write(rec); err != nil {
			return err
		}
		rowCount++
		if rowCount%streamBatchSize == 0 {
			cw.Flush()
			if err := cw.Error(); err != nil {
				return err
			}
		}
	}
	if err := rows.Err(); err != nil {
		return err
	}
	cw.Flush()
	return cw.Error()
}

func writeRowsJSON(
	rows *ghala.Rows,
	cols []string,
	colTypes []ghala.ColumnType,
	vals []any,
	ptrs []any,
	w io.Writer,
	jsonl bool,
) error {
	bw := bufio.NewWriter(w)
	enc := jsontext.NewEncoder(bw, jsontext.AllowDuplicateNames(true))

	if !jsonl {
		if err := enc.WriteToken(jsontext.BeginArray); err != nil {
			return err
		}
	}
	rowCount := 0
	for rows.Next() {
		if err := rows.Scan(ptrs...); err != nil {
			return err
		}
		if err := enc.WriteToken(jsontext.BeginObject); err != nil {
			return err
		}
		for i, col := range cols {
			if err := enc.WriteToken(jsontext.String(col)); err != nil {
				return err
			}
			cell := normalizeJSONCell(vals[i], typeNameAt(colTypes, i))
			if err := json.MarshalEncode(enc, cell); err != nil {
				return err
			}
		}
		if err := enc.WriteToken(jsontext.EndObject); err != nil {
			return err
		}
		rowCount++
		if rowCount%streamBatchSize == 0 {
			if err := bw.Flush(); err != nil {
				return err
			}
		}
	}
	if err := rows.Err(); err != nil {
		return err
	}
	if !jsonl {
		if err := enc.WriteToken(jsontext.EndArray); err != nil {
			return err
		}
		if err := bw.WriteByte('\n'); err != nil {
			return err
		}
	}
	return bw.Flush()
}

func normalizeJSONCell(v any, typeName string) any {
	switch x := v.(type) {
	case nil:
		return nil
	case float64:
		if math.IsNaN(x) {
			return "NaN"
		}
		if math.IsInf(x, 1) {
			return "Infinity"
		}
		if math.IsInf(x, -1) {
			return "-Infinity"
		}
		return x
	case []byte:
		if typeName == "json" {
			return jsontext.Value(x)
		}
		if typeName == "uuid" && len(x) == 16 {
			return formatUUIDBytes(x)
		}
		return x
	case [16]byte:
		return formatUUIDBytes(x[:])
	case time.Duration:
		return x.String()
	case []any:
		out := make([]any, len(x))
		for i, el := range x {
			out[i] = normalizeJSONCell(el, "")
		}
		return out
	default:
		return v
	}
}

func formatTextCell(v any, typeName, nullStr string) string {
	switch x := v.(type) {
	case nil:
		return nullStr
	case bool:
		return strconv.FormatBool(x)
	case int64:
		return strconv.FormatInt(x, 10)
	case float64:
		return strconv.FormatFloat(x, 'g', -1, 64)
	case string:
		return x
	case []byte:
		if typeName == "json" {
			return string(x)
		}
		if typeName == "uuid" && len(x) == 16 {
			return formatUUIDBytes(x)
		}
		return `x"` + hex.EncodeToString(x) + `"`
	case [16]byte:
		return formatUUIDBytes(x[:])
	case time.Time:
		return x.UTC().Format(time.RFC3339Nano)
	case time.Duration:
		return x.String()
	default:
		b, err := json.Marshal(normalizeJSONCell(v, typeName))
		if err != nil {
			return fmt.Sprint(v)
		}
		return string(b)
	}
}

func typeNameAt(colTypes []ghala.ColumnType, idx int) string {
	if idx >= 0 && idx < len(colTypes) {
		return colTypes[idx].TypeName
	}
	return ""
}

func formatUUIDBytes(b []byte) string {
	const hexDigits = "0123456789abcdef"
	var buf [36]byte
	pos := 0
	for i, c := range b[:16] {
		if i == 4 || i == 6 || i == 8 || i == 10 {
			buf[pos] = '-'
			pos++
		}
		buf[pos] = hexDigits[c>>4]
		buf[pos+1] = hexDigits[c&0x0f]
		pos += 2
	}
	return string(buf[:])
}
