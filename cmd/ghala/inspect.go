package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"math"
	"strings"

	"ghala.dev"
)

func printInspectUsage(w io.Writer) {
	_, _ = fmt.Fprintln(w, `Usage: ghala inspect <subcommand> --db <path> [flags]

Subcommands:
  header       Inspect Page 0 immutable prefix and ping-pong superblock slots
  wal          Inspect <db>-wal ping-pong headers, frames, and transaction digests
  page         Inspect envelope and type header for a non-superblock page (--id <N>)
  freelist     Walk Format v1 freelist trunk chains (requires key on encrypted DBs)

Flags:
  --db <path>        database file path
  --key-file <path>  path to encryption key file
  --key-stdin        read 64-hex-character encryption key line from stdin
  --raw-base         ignore active <db>.vacuum-tmp image and inspect <db> directly
  --base-only        ignore <db>-wal and inspect only the base image (page, freelist)
  --id <page_id>     non-superblock page ID to inspect (page)
  --format <fmt>     output format: text, json, jsonl`)
}

func runInspect(ctx context.Context, args []string, stdin io.Reader, stdout, stderr io.Writer) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	if len(args) == 0 {
		return errors.New("usage: ghala inspect <header|wal|page|freelist> --db <path> [flags]")
	}
	sub := args[0]
	rest := args[1:]
	switch sub {
	case "help", "-h", "--help":
		printInspectUsage(stdout)
		return nil
	case "header", "wal", "page", "freelist":
	default:
		return fmt.Errorf("unknown inspect subcommand %q (expected header, wal, page, or freelist)", sub)
	}

	fs := flag.NewFlagSet("inspect "+sub, flag.ContinueOnError)
	fs.SetOutput(stderr)
	cf := &commonFlags{allowedFormats: []string{"text", "json", "jsonl"}}
	var rawBase, baseOnly bool
	var pageID uint64
	var pageIDSet bool

	fs.StringVar(&cf.dbPath, "db", "", "database file path")
	fs.StringVar(&cf.keyFile, "key-file", "", "path to encryption key file")
	fs.BoolVar(&cf.keyStdin, "key-stdin", false, "read 64-hex-character encryption key line from stdin")
	fs.StringVar(&cf.format, "format", "text", "output format: text, json, jsonl")
	fs.BoolVar(&rawBase, "raw-base", false, "ignore active <db>.vacuum-tmp image and inspect <db> directly")
	if sub == "page" || sub == "freelist" {
		fs.BoolVar(&baseOnly, "base-only", false, "ignore <db>-wal and inspect only the base image")
	}
	if sub == "page" {
		fs.Uint64Var(&pageID, "id", 0, "non-superblock page ID to inspect")
	}

	if err := fs.Parse(rest); err != nil {
		return err
	}
	if err := validateAllowedFormat(cf.format, cf.allowedFormats); err != nil {
		return err
	}
	cf.dbPath = strings.TrimSpace(cf.dbPath)
	if cf.dbPath == "" {
		return errors.New("missing required --db flag")
	}
	if len(fs.Args()) > 0 {
		return fmt.Errorf("unexpected positional arguments: %v", fs.Args())
	}

	setFlags := make(map[string]bool)
	fs.Visit(func(f *flag.Flag) {
		setFlags[f.Name] = true
		if f.Name == "id" {
			pageIDSet = true
		}
	})

	opts := []ghala.InspectOption{ghala.WithInspectRawBase(rawBase)}
	if baseOnly {
		opts = append(opts, ghala.WithInspectBaseOnly(true))
	}
	key, hasKey, err := resolveRawEncryptionKey(cf, setFlags, stdin, false)
	if err != nil {
		return err
	}
	if hasKey {
		defer clear(key)
		opts = append(opts, ghala.WithInspectKey(key))
	}

	switch sub {
	case "header":
		rep, ierr := ghala.InspectHeader(cf.dbPath, opts...)
		if ierr != nil {
			if rep.FileSizeBytes > 0 || rep.Superblock.Magic != "" {
				_ = printInspectHeader(rep, cf.format, stdout)
			}
			return wrapInspectErr(cf.dbPath, ierr)
		}
		return printInspectHeader(rep, cf.format, stdout)
	case "wal":
		rep, ierr := ghala.InspectWAL(cf.dbPath, opts...)
		if ierr != nil {
			return wrapInspectErr(cf.dbPath, ierr)
		}
		return printInspectWAL(rep, cf.format, stdout)
	case "page":
		if !pageIDSet {
			return errors.New("missing required --id flag for inspect page")
		}
		if pageID > math.MaxUint32 {
			return fmt.Errorf("page id %d out of uint32 range", pageID)
		}
		rep, ierr := ghala.InspectPage(cf.dbPath, uint32(pageID), opts...)
		if ierr != nil {
			return wrapInspectErr(cf.dbPath, ierr)
		}
		return printInspectPage(rep, cf.format, stdout)
	case "freelist":
		rep, ierr := ghala.InspectFreelist(cf.dbPath, opts...)
		if ierr != nil {
			return wrapInspectErr(cf.dbPath, ierr)
		}
		return printInspectFreelist(rep, cf.format, stdout)
	default:
		return nil
	}
}

func wrapInspectErr(dbPath string, err error) error {
	if errors.Is(err, ghala.ErrLocked) {
		return fmt.Errorf(
			"cannot acquire shared lock on %q (held by an active read-write process; stop the writer first): %w",
			dbPath,
			err,
		)
	}
	return err
}

func writeInspectJSON(v any, format string, w io.Writer) error {
	return writeJSONValue(w, v, format == "json")
}

func printInspectHeader(rep ghala.HeaderInspectReport, format string, w io.Writer) error {
	if format == "json" || format == "jsonl" {
		return writeInspectJSON(rep, format, w)
	}
	sb := rep.Superblock
	_, err := fmt.Fprintf(
		w,
		"magic=%s magic_valid=%t prefix_crc_valid=%t file_size_bytes=%d from_vacuum_tmp=%t\n"+
			"format_major=%d page_size=%d reserved_bytes=%d encrypted=%t decrypted=%t db_salt=%d active_slot=%d\n",
		sb.Magic, sb.MagicValid, sb.PrefixCRCValid, rep.FileSizeBytes, rep.FromVacuumTemp,
		sb.FormatMajor, sb.PageSize, sb.ReservedBytesPerPage, sb.Encrypted, sb.Decrypted, sb.DBSalt, sb.ActiveSlot,
	)
	if err != nil {
		return err
	}
	if sb.Error != "" {
		if _, err := fmt.Fprintf(w, "error=%s\n", sb.Error); err != nil {
			return err
		}
	}
	for i, slot := range sb.Slots {
		if sb.ActiveSlot == 0 && sb.ActiveMeta != nil && sb.ActiveMeta.MetaSeq == 1 && i == 1 {
			continue
		}
		if !slot.Valid && slot.Error != "" {
			if _, err := fmt.Fprintf(w, "slot=%d valid=false error=%s\n", i, slot.Error); err != nil {
				return err
			}
		}
	}
	if sb.ActiveMeta == nil {
		return nil
	}
	m := sb.ActiveMeta
	_, err = fmt.Fprintf(
		w,
		"meta_seq=%d checkpoint_lsn=%d wal_generation=%d total_pages=%d schema_root=%d "+
			"schema_epoch=%d freelist_head=%d freelist_total_pages=%d encrypted_page_writes=%d\n",
		m.MetaSeq, m.CheckpointLSN, m.WALGeneration, m.TotalPages, m.SchemaRootPageID,
		m.SchemaEpoch, m.FreeListHead, m.FreeListTotalPages, m.EncryptedPageWrites,
	)
	return err
}

func printInspectWAL(rep ghala.WALInspectReport, format string, w io.Writer) error {
	if format == "json" || format == "jsonl" {
		return writeInspectJSON(rep, format, w)
	}
	if _, err := fmt.Fprintf(
		w,
		"exists=%t size_bytes=%d from_vacuum_tmp=%t active_wal_gen=%d base_wal_gen=%d stale_generation=%t\n"+
			"total_frames=%d committed_txs=%d committed_page_frames=%d aborted_txs=%d "+
			"uncommitted_frames=%d torn_tail_offset=%d max_committed_lsn=%d\n",
		rep.Exists, rep.SizeBytes, rep.FromVacuumTemp, rep.ActiveWALGeneration, rep.BaseWALGeneration,
		rep.StaleGeneration, rep.TotalFrames, rep.CommittedTxCount, rep.CommittedPageFrames,
		rep.AbortedTxCount, rep.UncommittedFrames, rep.TornTailOffset, rep.MaxCommittedLSN,
	); err != nil {
		return err
	}
	if rep.KeylessWarning != "" {
		if _, err := fmt.Fprintf(w, "warning=%s\n", rep.KeylessWarning); err != nil {
			return err
		}
	}
	if len(rep.Errors) > 0 {
		if _, err := fmt.Fprintf(w, "errors=%s\n", strings.Join(rep.Errors, "; ")); err != nil {
			return err
		}
	}
	return nil
}

func printInspectPage(rep ghala.PageInspectReport, format string, w io.Writer) error {
	if format == "json" || format == "jsonl" {
		return writeInspectJSON(rep, format, w)
	}
	p := rep.Page
	if _, err := fmt.Fprintf(
		w,
		"page_id=%d source=%s from_vacuum_tmp=%t wal_offset=%d wal_lsn=%d\n"+
			"kind=%s (%d) flags=%d encrypted=%t aead_verified=%t crc_valid=%t reserved_tail_zero=%t page_lsn=%d\n",
		p.PageID, rep.Source, rep.FromVacuumTemp, rep.WALOffset, rep.WALLSN,
		p.KindName, p.Kind, p.Flags, p.Encrypted, p.AEADVerified, p.CRCValid, p.ReservedTailZero, p.PageLSN,
	); err != nil {
		return err
	}
	if p.Slotted != nil {
		if _, err := fmt.Fprintf(
			w,
			"slotted cell_count=%d content_start=%d frag_free=%d prev_leaf=%d next_leaf=%d rightmost=%d\n",
			p.Slotted.CellCount, p.Slotted.ContentStart, p.Slotted.FragFree,
			p.Slotted.PrevLeaf, p.Slotted.NextLeaf, p.Slotted.RightmostChild,
		); err != nil {
			return err
		}
	}
	if p.Chain != nil {
		if _, err := fmt.Fprintf(
			w,
			"chain next_page_id=%d chunk_bytes=%d chain_seq=%d\n",
			p.Chain.NextPageID, p.Chain.ChunkBytes, p.Chain.ChainSeq,
		); err != nil {
			return err
		}
	}
	if p.FreeList != nil {
		if _, err := fmt.Fprintf(
			w,
			"freelist next_trunk=%d entry_count=%d\n",
			p.FreeList.NextTrunk, p.FreeList.EntryCount,
		); err != nil {
			return err
		}
	}
	if p.Error != "" {
		if _, err := fmt.Fprintf(w, "error=%s\n", p.Error); err != nil {
			return err
		}
	}
	return nil
}

func printInspectFreelist(rep ghala.FreelistInspectReport, format string, w io.Writer) error {
	if format == "json" || format == "jsonl" {
		return writeInspectJSON(rep, format, w)
	}
	if _, err := fmt.Fprintf(
		w,
		"source=%s from_vacuum_tmp=%t freelist_head=%d freelist_total_pages=%d "+
			"counted_free_pages=%d trunk_count=%d matches_meta_total=%t\n",
		rep.Source, rep.FromVacuumTemp, rep.FreeListHead, rep.FreeListTotalPages,
		rep.CountedFreePages, rep.TrunkCount, rep.MatchesMetaTotal,
	); err != nil {
		return err
	}
	for _, t := range rep.Trunks {
		if _, err := fmt.Fprintf(
			w,
			"  trunk page_id=%d next_trunk=%d entry_count=%d source=%s\n",
			t.PageID, t.NextTrunk, t.EntryCount, t.Source,
		); err != nil {
			return err
		}
	}
	if len(rep.Issues) > 0 {
		if _, err := fmt.Fprintf(w, "issues=%s\n", strings.Join(rep.Issues, "; ")); err != nil {
			return err
		}
	}
	return nil
}
