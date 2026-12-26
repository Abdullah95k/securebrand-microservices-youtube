package main

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"log/slog"
	"os"
	"path/filepath"
	"text/tabwriter"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/Abdullah95k/securebrand-microservices-youtube/internal/erasure"
	"github.com/Abdullah95k/securebrand-microservices-youtube/internal/media"
	"github.com/Abdullah95k/securebrand-microservices-youtube/internal/privacy"
	"github.com/Abdullah95k/securebrand-microservices-youtube/internal/rawscrub"
)

// suppressor is the suppression list as it is now.
func suppressor(ctx context.Context, pool *pgxpool.Pool) (*privacy.Suppressor, error) {
	keyer, err := privacy.LoadKeyer(pathFromEnv(EnvPrivacyKeyFile, DefaultPrivacyKeyFile))
	if err != nil {
		return nil, fmt.Errorf("privacy key: %w", err)
	}
	sup := privacy.NewSuppressor(keyer)
	return sup, sup.Refresh(ctx, pool)
}

func privacyService(ctx context.Context, pool *pgxpool.Pool, log *slog.Logger) (*erasure.Service, error) {
	keyer, err := privacy.LoadKeyer(pathFromEnv(EnvPrivacyKeyFile, DefaultPrivacyKeyFile))
	if err != nil {
		return nil, fmt.Errorf("privacy key: %w", err)
	}
	sup := privacy.NewSuppressor(keyer)
	if err := sup.Refresh(ctx, pool); err != nil {
		return nil, err
	}
	store, err := openStorage(log)
	if err != nil {
		return nil, err
	}
	raw, err := openRawBucket()
	if err != nil {
		return nil, err
	}
	return &erasure.Service{Pool: pool, Keyer: keyer, Sup: sup, Log: log, Media: store, Raw: raw}, nil
}

// openRawBucket opens the raw bucket (YT_RAW_STORAGE_FILE) to rewrite the
// files naming an erased account; nil when there is none.
func openRawBucket() (rawscrub.Store, error) {
	objects, err := media.Load(pathFromEnv(EnvRawStorageFile, DefaultRawStorageFile))
	if errors.Is(err, media.ErrNotConfigured) {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("raw bucket: %w", err)
	}
	rs, ok := objects.(rawscrub.Store)
	if !ok {
		return nil, fmt.Errorf("raw bucket: %T can't list its files", objects)
	}
	return rs, nil
}

// rawScrub reads the raw files not read yet and rewrites those naming an
// account erased under D-098 (the owner's follow-up of 20 December).
// Nothing without a raw bucket.
func rawScrub(ctx context.Context, pool *pgxpool.Pool, log *slog.Logger, budget int) error {
	raw, err := openRawBucket()
	if raw == nil || err != nil {
		return err
	}
	keyer, err := privacy.LoadKeyer(pathFromEnv(EnvPrivacyKeyFile, DefaultPrivacyKeyFile))
	if err != nil {
		return fmt.Errorf("privacy key: %w", err)
	}
	sup := privacy.NewSuppressor(keyer)
	if err := sup.Refresh(ctx, pool); err != nil {
		return err
	}
	res, err := (&rawscrub.Scrubber{Pool: pool, Store: raw, Keyer: keyer, Sup: sup, Log: log, Budget: budget}).Run(ctx)
	if res != (rawscrub.Result{}) {
		log.Info("raw files scrubbed", "read", res.Read, "rewritten", res.Rewritten, "deleted", res.Dropped, "unreadable", res.Unreadable)
	}
	return err
}

// refreshSuppression reloads sup every minute until ctx ends. An
// erasure's second pass, 10 minutes after the first (erasure.SecondPass),
// relies on every replica's list being at most that old.
func refreshSuppression(ctx context.Context, pool *pgxpool.Pool, sup *privacy.Suppressor, log *slog.Logger) {
	t := time.NewTicker(time.Minute)
	defer t.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-t.C:
			if err := sup.Refresh(ctx, pool); err != nil && ctx.Err() == nil {
				log.Warn("refreshing the suppression list failed", "err", err)
			}
		}
	}
}

// storagePath is the storage settings file.
func storagePath() string { return pathFromEnv(EnvStorageFile, media.DefaultConfigFile) }

// openStorage opens the object store; nil (and no error) when there is no
// storage settings file.
func openStorage(log *slog.Logger) (media.Store, error) {
	store, err := media.Load(storagePath())
	if errors.Is(err, media.ErrNotConfigured) {
		log.Info("no object storage configured: media and the archive are off", "settings", storagePath())
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("storage: %w", err)
	}
	return store, nil
}

// eraseCmd is retired (the owner's D-098): erasure requests come from the
// client service on lifecycle.erasure.v1, and only an account's personal
// data is erased; its content is kept under a replacement.
func eraseCmd(ctx context.Context, pool *pgxpool.Pool, log *slog.Logger, out io.Writer, args []string) error {
	return errors.New(`"ytcollect erase" is retired (the owner's D-098): erasure requests come from the client service ` +
		`on lifecycle.erasure.v1, and only an account's personal data is erased; "ytcollect erasures" lists them`)
}

// erasuresCmd lists requests (finished ones show no target, only status;
// a request from lifecycle.erasure.v1 shows its order reference, "D-098/…").
func erasuresCmd(ctx context.Context, pool *pgxpool.Pool, out io.Writer) error {
	rows, err := pool.Query(ctx, `SELECT id, kind, status, COALESCE(order_ref, requested_by, ''), received_at, done_at, COALESCE(outcome, ''), COALESCE(error, '')
		FROM erasure_requests ORDER BY id DESC LIMIT 100`)
	if err != nil {
		return err
	}
	defer rows.Close()
	tw := tabwriter.NewWriter(out, 0, 2, 2, ' ', 0)
	fmt.Fprintln(tw, "ID\tKIND\tSTATUS\tREQUEST\tRECEIVED\tDONE\tANSWER\tERROR")
	for rows.Next() {
		var id int64
		var kind, status, by, outcome, e string
		var received time.Time
		var done *time.Time
		if err := rows.Scan(&id, &kind, &status, &by, &received, &done, &outcome, &e); err != nil {
			return err
		}
		d := ""
		if done != nil {
			d = done.UTC().Format(time.RFC3339)
		}
		fmt.Fprintf(tw, "%d\t%s\t%s\t%s\t%s\t%s\t%s\t%s\n", id, kind, status, by, received.UTC().Format(time.RFC3339), d, outcome, e)
	}
	return tw.Flush()
}

// privacyAuditCmd runs the suppression audit once (the scheduler runs it daily).
func privacyAuditCmd(ctx context.Context, pool *pgxpool.Pool, log *slog.Logger, out io.Writer) error {
	s, err := privacyService(ctx, pool, log)
	if err != nil {
		return err
	}
	res, err := s.Audit(ctx)
	if err != nil {
		return err
	}
	fmt.Fprintf(out, "suppressed items found in the database and erased again: %d %v\n", res.Total(), res.Violations)
	return nil
}

// exportCmd writes comments as JSON lines. With -pseudonymize (or the
// retention setting "pseudonymize_exports") authors appear as a keyed hash
// instead of an ID, handle or name; unique-author counts still work.
func exportCmd(ctx context.Context, pool *pgxpool.Pool, log *slog.Logger, args []string) error {
	fs := flag.NewFlagSet("export", flag.ContinueOnError)
	since := fs.Duration("since", 24*time.Hour, "comments first seen in this window")
	outPath := fs.String("out", "", "output file (default: standard output)")
	pseudo := fs.Bool("pseudonymize", false, "also add each author's keyed hash (author_key); names and IDs are kept (the owner, 20 December)")
	relevantOnly := fs.Bool("relevant", false, "only comments on Iraq-relevant videos and posts")
	if err := fs.Parse(args); err != nil {
		return err
	}
	s, err := privacyService(ctx, pool, log)
	if err != nil {
		return err
	}
	ret, err := privacy.LoadRetention(ctx, pool)
	if err != nil {
		return err
	}
	// The owner, 20 December: "Show the names and all information of all
	// accounts/pages not just codes". Authors keep their IDs and names; a
	// keyed hash is only added beside them when asked, for anything that
	// still joins on it.
	withKey := *pseudo || ret.PseudonymizeExports
	var w io.Writer = os.Stdout
	if *outPath != "" {
		f, err := os.OpenFile(*outPath, os.O_CREATE|os.O_TRUNC|os.O_WRONLY, 0o600)
		if err != nil {
			return err
		}
		defer f.Close()
		w = f
	}
	bw := bufio.NewWriter(w)
	defer bw.Flush()
	rows, err := pool.Query(ctx, `SELECT c.id, c.parent_kind, c.parent_id, c.channel_id, COALESCE(c.thread_id, ''),
			COALESCE(c.author_id, ''), COALESCE(c.author_handle, ''), c.text, c.published_at, c.likes_min, c.reply_count,
			c.pinned, c.hearted, c.edited, c.deleted_at, c.first_seen
		FROM comments c
		LEFT JOIN videos v ON c.parent_kind = 'video' AND v.id = c.parent_id
		LEFT JOIN posts p ON c.parent_kind = 'post' AND p.id = c.parent_id
		WHERE c.first_seen >= $1 AND (NOT $2 OR COALESCE(v.relevant, p.relevant, false))
		ORDER BY c.first_seen`, time.Now().Add(-*since), *relevantOnly)
	if err != nil {
		return err
	}
	defer rows.Close()
	enc := json.NewEncoder(bw)
	n := 0
	for rows.Next() {
		var rec struct {
			ID         string     `json:"id"`
			ParentKind string     `json:"parent_kind"`
			ParentID   string     `json:"parent_id"`
			ChannelID  string     `json:"channel_id"`
			ThreadID   string     `json:"thread_id,omitempty"`
			AuthorID   string     `json:"author_id,omitempty"`
			Author     string     `json:"author,omitempty"`
			AuthorKey  string     `json:"author_key,omitempty"`
			Text       string     `json:"text"`
			Published  *time.Time `json:"published_at,omitempty"`
			Likes      *int64     `json:"likes_min,omitempty"`
			Replies    *int32     `json:"reply_count,omitempty"`
			Pinned     bool       `json:"pinned"`
			Hearted    bool       `json:"hearted"`
			Edited     bool       `json:"edited"`
			Deleted    *time.Time `json:"deleted_at,omitempty"`
			FirstSeen  time.Time  `json:"first_seen"`
		}
		if err := rows.Scan(&rec.ID, &rec.ParentKind, &rec.ParentID, &rec.ChannelID, &rec.ThreadID, &rec.AuthorID, &rec.Author,
			&rec.Text, &rec.Published, &rec.Likes, &rec.Replies, &rec.Pinned, &rec.Hearted, &rec.Edited, &rec.Deleted, &rec.FirstSeen); err != nil {
			return err
		}
		if withKey && rec.AuthorID != "" {
			rec.AuthorKey = s.Keyer.AuthorKey(rec.AuthorID)
		}
		if err := enc.Encode(rec); err != nil {
			return err
		}
		n++
	}
	log.Info("export done", "comments", n, "author_key", withKey)
	return rows.Err()
}

// Where the scheduler keeps its hourly copy of the suppression list (next
// to the daily database dumps, so it is copied off the server with them).
const (
	EnvBackupDir     = "YT_BACKUP_DIR"
	DefaultBackupDir = "/var/lib/securebrand-youtube/backups"
	suppressionCopy  = "suppression-list.jsonl"
)

// copySuppressionList writes the list copy to the backup folder and, when
// object storage is configured, to the store.
func copySuppressionList(ctx context.Context, pool *pgxpool.Pool, log *slog.Logger) error {
	var buf bytes.Buffer
	if _, err := privacy.ExportList(ctx, pool, &buf); err != nil {
		return err
	}
	dir := pathFromEnv(EnvBackupDir, DefaultBackupDir)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return err
	}
	p := filepath.Join(dir, suppressionCopy)
	if err := os.WriteFile(p+".tmp", buf.Bytes(), 0o600); err != nil {
		return err
	}
	if err := os.Rename(p+".tmp", p); err != nil {
		return err
	}
	if fileExists(storagePath()) {
		store, err := openStorage(log)
		if err != nil {
			return err
		}
		return store.Put(ctx, "backups/"+suppressionCopy, "application/x-ndjson", buf.Bytes())
	}
	return nil
}

// suppressionCmd exports or imports the suppression list.
func suppressionCmd(ctx context.Context, pool *pgxpool.Pool, out io.Writer, args []string) error {
	usage := errors.New("usage: ytcollect suppression export | import <file>   (keyed hashes only: no names or IDs)")
	if len(args) == 0 {
		return usage
	}
	switch args[0] {
	case "export":
		n, err := privacy.ExportList(ctx, pool, out)
		if err == nil {
			fmt.Fprintf(os.Stderr, "%d entries\n", n)
		}
		return err
	case "import":
		if len(args) != 2 {
			return usage
		}
		f, err := os.Open(args[1])
		if err != nil {
			return err
		}
		defer f.Close()
		n, err := privacy.ImportList(ctx, pool, f)
		if err == nil {
			fmt.Fprintf(out, "%d entries added; now run: ytcollect privacy-audit\n", n)
		}
		return err
	default:
		return usage
	}
}
