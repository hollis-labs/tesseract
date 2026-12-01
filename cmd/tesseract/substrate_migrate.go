package main

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"errors"
	"flag"
	"fmt"
	"io"
	"net/url"
	"os"
	"path/filepath"

	"github.com/hollis-labs/tesseract/internal/contextstore"
)

func migrateFromCommand(ctx context.Context, args []string, stdout, stderr io.Writer) error {
	flags := flag.NewFlagSet("substrate migrate-from", flag.ContinueOnError)
	flags.SetOutput(stderr)
	source := flags.String("from", "", "v2 corpus backup directory or closed SQLite queue snapshot")
	target := flags.String("to", "", "new SQLite file")
	records := flags.String("records", "", "new payload directory (required for a corpus backup)")
	if err := flags.Parse(args); err != nil {
		if errors.Is(err, flag.ErrHelp) {
			return nil
		}
		return err
	}
	if *source == "" || *target == "" || flags.NArg() != 0 {
		return errors.New("migrate-from requires --from <snapshot> --to <new file>")
	}
	info, err := os.Lstat(*source)
	if err != nil {
		return err
	}
	if info.IsDir() {
		if *records == "" {
			return errors.New("--records is required for a corpus backup")
		}
		info, err := restoreCorpusBackup(ctx, *source, *target, *records)
		if err != nil {
			return err
		}
		_, err = fmt.Fprintf(stdout, "restored verified corpus backup (%d records, %d files)\n", info.RecordCount, info.Files)
		return err
	}
	if *records != "" {
		return errors.New("--records requires a v2 corpus backup directory")
	}
	checksum, err := copySQLiteSnapshot(ctx, *source, *target)
	if err != nil {
		return err
	}
	_, err = fmt.Fprintf(stdout, "verified SQLite snapshot SHA-256 %x\n", checksum)
	return err
}

func copySQLiteSnapshot(ctx context.Context, source, target string) ([]byte, error) {
	for _, base := range []string{source, target} {
		for _, suffix := range []string{"-wal", "-shm", "-journal"} {
			if _, err := os.Lstat(base + suffix); !errors.Is(err, os.ErrNotExist) {
				if err != nil {
					return nil, err
				}
				return nil, fmt.Errorf("SQLite sidecar is present: %s", base+suffix)
			}
		}
	}
	info, err := os.Lstat(source)
	if err != nil {
		return nil, err
	}
	if !info.Mode().IsRegular() {
		return nil, errors.New("source snapshot must be a regular file")
	}
	src, err := os.Open(source)
	if err != nil {
		return nil, err
	}
	defer src.Close()

	dst, err := os.CreateTemp(filepath.Dir(target), ".tesseract-import-*")
	if err != nil {
		return nil, err
	}
	defer os.Remove(dst.Name())
	defer dst.Close()
	digest := sha256.New()
	n, err := io.Copy(io.MultiWriter(dst, digest), src)
	if err != nil {
		return nil, err
	}
	after, err := src.Stat()
	if err != nil {
		return nil, err
	}
	if n != info.Size() || !os.SameFile(info, after) || after.Size() != info.Size() || !after.ModTime().Equal(info.ModTime()) {
		return nil, errors.New("source snapshot changed during import")
	}
	if err := dst.Sync(); err != nil {
		return nil, err
	}
	if err := dst.Close(); err != nil {
		return nil, err
	}
	if err := verifyQueueSnapshot(ctx, dst.Name()); err != nil {
		return nil, err
	}
	// Link only after validation. This is atomic and fails if the destination
	// already exists, even if another importer created it after we started.
	if err := os.Link(dst.Name(), target); err != nil {
		return nil, err
	}
	return digest.Sum(nil), nil
}

func verifyQueueSnapshot(ctx context.Context, file string) error {
	abs, err := filepath.Abs(file)
	if err != nil {
		return err
	}
	uri := url.URL{Scheme: "file", Path: abs, RawQuery: "mode=ro&immutable=1"}
	db, err := sql.Open("sqlite", uri.String())
	if err != nil {
		return err
	}
	defer db.Close()
	var count int
	if err := db.QueryRowContext(ctx, "SELECT count(*) FROM sqlite_schema WHERE type = 'table' AND name IN ('jobs','failed_jobs')").Scan(&count); err != nil {
		return err
	}
	if count != 2 {
		return errors.New("not a Tesseract queue snapshot: jobs and failed_jobs tables are required")
	}
	for _, check := range []string{
		"SELECT id, queue, type, payload, attempts, max_tries, reserved_at, available_at, created_at FROM jobs LIMIT 0",
		"SELECT id, queue, type, payload, error, attempts, failed_at FROM failed_jobs LIMIT 0",
	} {
		rows, err := db.QueryContext(ctx, check)
		if err != nil {
			return fmt.Errorf("invalid Tesseract queue schema: %w", err)
		}
		if err := rows.Close(); err != nil {
			return err
		}
	}
	var check string
	if err := db.QueryRowContext(ctx, "PRAGMA integrity_check").Scan(&check); err != nil {
		return err
	}
	if check != "ok" {
		return fmt.Errorf("SQLite integrity check failed: %s", check)
	}
	return nil
}

func restoreCorpusBackup(ctx context.Context, source, target, records string) (info contextstore.BackupInfo, err error) {
	info, err = contextstore.InspectBackup(source)
	if err != nil {
		return info, err
	}
	if info.FormatVersion != contextstore.BackupFormatVersion {
		return info, errors.New("corpus migration requires a whole-store v2 backup")
	}
	// Claim both paths before opening the new store. Restore is allowed to
	// replace its own empty staging store, never a database we didn't create.
	if err := os.Mkdir(records, 0o700); err != nil {
		return info, err
	}
	defer func() {
		if err != nil {
			_ = os.RemoveAll(records)
		}
	}()
	for _, suffix := range []string{"-wal", "-shm", "-journal"} {
		if _, err := os.Lstat(target + suffix); !errors.Is(err, os.ErrNotExist) {
			if err != nil {
				return info, err
			}
			return info, fmt.Errorf("SQLite sidecar is present: %s", target+suffix)
		}
	}
	f, err := os.OpenFile(target, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600)
	if err != nil {
		return info, err
	}
	defer func() {
		if err != nil {
			for _, suffix := range []string{"", "-wal", "-shm", "-journal"} {
				_ = os.Remove(target + suffix)
			}
		}
	}()
	if err := f.Close(); err != nil {
		return info, err
	}
	store, err := contextstore.Open(ctx, contextstore.Config{
		RootDir: filepath.Dir(target), DBPath: target, RecordsDir: records,
	})
	if err != nil {
		return info, err
	}
	defer func() { err = errors.Join(err, store.Close()) }()
	if err := store.RestoreBackup(ctx, source); err != nil {
		return info, err
	}
	return info, nil
}
