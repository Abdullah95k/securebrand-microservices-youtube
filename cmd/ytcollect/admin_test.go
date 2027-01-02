package main

import (
	"context"
	"io"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/Abdullah95k/securebrand-microservices-youtube/internal/db/dbtest"
	"github.com/Abdullah95k/securebrand-microservices-youtube/internal/discovery"
	"github.com/Abdullah95k/securebrand-microservices-youtube/internal/erasure"
	"github.com/Abdullah95k/securebrand-microservices-youtube/internal/kwstore"
	"github.com/Abdullah95k/securebrand-microservices-youtube/internal/policy"
	"github.com/Abdullah95k/securebrand-microservices-youtube/internal/registry"
)

var quietLog = slog.New(slog.NewTextHandler(io.Discard, nil))

func TestChannelsAndHealthCommands(t *testing.T) {
	pool := dbtest.New(t)
	ctx := context.Background()
	list := filepath.Join(t.TempDir(), "channels.txt")
	_ = os.WriteFile(list, []byte("# my list\n@fakeone\n\nhttps://www.youtube.com/@faketwo  # note\n"), 0o600)
	var out strings.Builder
	if err := channelsCmd(ctx, pool, &out, []string{"import", "-tier", "B", list}); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(out.String(), "2 channel(s) queued") {
		t.Errorf("import output %q", out.String())
	}
	if in, err := registry.PendingInput(ctx, pool, "https://www.youtube.com/@faketwo"); err != nil || in.Tier != policy.B {
		t.Errorf("input %+v, err %v", in, err)
	}
	if err := channelsCmd(ctx, pool, &out, []string{"add", "-kind", "mention", "-tier", "A", "@x"}); err == nil {
		t.Error("a mention channel in tier A must be refused")
	}
	if err := registry.List(ctx, pool, nil, "UCfakeADMIN0000000000001", registry.Input{Input: "@fakeone", Tier: policy.B}); err != nil {
		t.Fatal(err)
	}
	if err := channelsCmd(ctx, pool, &out, []string{"set", "-tier", "a", "UCfakeADMIN0000000000001"}); err != nil {
		t.Fatal(err)
	}
	out.Reset()
	if err := channelsCmd(ctx, pool, &out, []string{"list"}); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(out.String(), "UCfakeADMIN0000000000001  @fakeone  core  A") {
		t.Errorf("list output:\n%s", out.String())
	}
	out.Reset()
	if err := switchCmd(ctx, pool, &out, []string{"backfill", "off"}); err != nil {
		t.Fatal(err)
	}
	out.Reset()
	if err := healthCmd(ctx, pool, &out); err != nil {
		t.Fatal(err)
	}
	h := out.String()
	for _, want := range []string{"P0        resolve", "backfill", "OFF", "Listed channels: 1."} {
		if !strings.Contains(h, want) {
			t.Errorf("health misses %q:\n%s", want, h)
		}
	}
	if err := channelsCmd(ctx, pool, &out, []string{"unlist", "-reason", "test", "UCfakeADMIN0000000000001"}); err != nil {
		t.Fatal(err)
	}
}

// The owner, 23 December: an import keeps who first found a channel.
func TestChannelsImportAddedBy(t *testing.T) {
	pool := dbtest.New(t)
	ctx := context.Background()
	list := filepath.Join(t.TempDir(), "mention.txt")
	_ = os.WriteFile(list, []byte("UCfakeIMPORT000000000001\n"), 0o600)
	run := func(args ...string) error {
		var out strings.Builder
		return channelsCmd(ctx, pool, &out, append(append([]string{"import", "-kind", "mention", "-tier", "M"}, args...), list))
	}
	by := func(want string) {
		t.Helper()
		if in, err := registry.PendingInput(ctx, pool, "UCfakeIMPORT000000000001"); err != nil || in.AddedBy != want || in.Kind != registry.Mention {
			t.Errorf("input %+v, err %v; want added by %s", in, err, want)
		}
	}
	if err := run(); err != nil {
		t.Fatal(err)
	}
	by(registry.ByAdmin) // as before, without the flag
	if err := run("-added-by", "discovery", "-reason", "an old list"); err != nil {
		t.Fatal(err)
	}
	by(registry.ByDiscovery) // a repeat takes the new value
	ranked := func(want bool) {
		t.Helper()
		if in, err := registry.PendingInput(ctx, pool, "UCfakeIMPORT000000000001"); err != nil || in.Ranked != want {
			t.Errorf("input %+v, err %v; want ranked %v", in, err, want)
		}
	}
	ranked(false)
	if err := run("-added-by", "discovery", "-ranked"); err != nil {
		t.Fatal(err)
	}
	ranked(true) // it waits in the ranking (runbook §35)
	if err := run("-added-by", "discovery"); err != nil {
		t.Fatal(err)
	}
	ranked(false)

	// Listed as the resolve job does it, it moves up at 10% (D-076).
	in, err := registry.PendingInput(ctx, pool, "UCfakeIMPORT000000000001")
	if err != nil {
		t.Fatal(err)
	}
	if err := registry.List(ctx, pool, nil, in.Input, in); err != nil {
		t.Fatal(err)
	}
	if moved, err := discovery.MentionToCore(ctx, pool, discovery.ShareOff, in.Input, 1, 15, time.Now()); err != nil || moved {
		t.Errorf("moved %v (%v) at 7%%; want it left as a mention channel", moved, err)
	}
	if moved, err := discovery.MentionToCore(ctx, pool, discovery.ShareOff, in.Input, 2, 15, time.Now()); err != nil || !moved {
		t.Errorf("moved %v (%v) at 13%%; want the imported channel in full", moved, err)
	}
	if err := run("-added-by", "Discovery"); err == nil {
		t.Error("an unknown value must be refused: the channels would silently never move up")
	}
}

func TestKeywordsCommand(t *testing.T) {
	pool := dbtest.New(t)
	ctx := context.Background()
	var out strings.Builder
	if err := keywordsCmd(ctx, pool, &out, []string{"import-seed"}); err != nil {
		t.Fatal(err)
	}
	if err := keywordsCmd(ctx, pool, &out, []string{"add", "-kind", "brand", "-variants", "Zqbrand|زيكيو", "Zqbrand"}); err != nil {
		t.Fatal(err)
	}
	out.Reset()
	if err := keywordsCmd(ctx, pool, &out, []string{"list"}); err != nil {
		t.Fatal(err)
	}
	line := func() []string {
		for _, l := range strings.Split(out.String(), "\n") {
			if f := strings.Fields(l); len(f) > 1 && f[1] == "Zqbrand" {
				return f
			}
		}
		return nil
	}
	f := line()
	if len(f) < 9 || f[2] != "brand" || f[3] != "admin" || f[4] != "true" || f[6] != "false" || !strings.Contains(out.String(), "Zqbrand | زيكيو") {
		t.Fatalf("list output:\n%s", out.String())
	}
	id := f[0]
	if err := keywordsCmd(ctx, pool, &out, []string{"set", "-active=false", id}); err != nil {
		t.Fatal(err)
	}
	out.Reset()
	_ = keywordsCmd(ctx, pool, &out, []string{"list"})
	if f := line(); len(f) < 5 || f[4] != "false" {
		t.Errorf("after set:\n%s", out.String())
	}
	if err := keywordsCmd(ctx, pool, &out, []string{"remove", id}); err != nil {
		t.Fatal(err)
	}
}

func TestEraseAndExportCommands(t *testing.T) {
	pool := dbtest.New(t)
	ctx := context.Background()
	key := filepath.Join(t.TempDir(), "privacy_key")
	_ = os.WriteFile(key, []byte("test-secret-0123456789abcdef-0123456789"), 0o600)
	t.Setenv(EnvPrivacyKeyFile, key)
	if err := registry.List(ctx, pool, nil, "UCfakeADMIN0000000000002", registry.Input{Input: "UCfakeADMIN0000000000002"}); err != nil {
		t.Fatal(err)
	}
	_, _ = pool.Exec(ctx, `INSERT INTO videos (id, channel_id, kind, relevant) VALUES ('fakeXv1', 'UCfakeADMIN0000000000002', 'video', true)`)
	_, _ = pool.Exec(ctx, `INSERT INTO comments (id, parent_kind, parent_id, channel_id, author_id, author_handle, text, text_hash, first_seen, last_seen)
		VALUES ('fakeXc1', 'video', 'fakeXv1', 'UCfakeADMIN0000000000002', 'UCfakeADMINAUTHOR0000001', '@someone', 'hello', '\x00', now(), now())`)
	var out strings.Builder
	// The owner's D-098: requests come from lifecycle.erasure.v1, so the
	// command that took them by hand is retired.
	if err := eraseCmd(ctx, pool, quietLog, &out, []string{"-kind", "comment", "-by", "ticket 9", "fakeXc1"}); err == nil ||
		!strings.Contains(err.Error(), "retired") {
		t.Errorf("erase must say it is retired: %v", err)
	}
	s, err := privacyService(ctx, pool, quietLog)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := s.Record(ctx, erasure.Subject{ID: "UCfakeADMIN0000000000003", Replacement: "erased:fakeADMIN",
		RequestRef: "fake-request-1", EventID: "fake-event-1", OrderRef: "D-098/fake-1"}); err != nil {
		t.Fatal(err)
	}
	out.Reset()
	if err := erasuresCmd(ctx, pool, &out); err != nil || !strings.Contains(out.String(), "account  recorded  D-098/fake-1") {
		t.Errorf("erasures: %v\n%s", err, out.String())
	}
	file := filepath.Join(t.TempDir(), "export.jsonl")
	if err := exportCmd(ctx, pool, quietLog, []string{"-pseudonymize", "-relevant", "-out", file}); err != nil {
		t.Fatal(err)
	}
	data, _ := os.ReadFile(file)
	// The owner, 20 December: names and IDs stay; -pseudonymize only adds
	// the keyed hash beside them.
	if !strings.Contains(string(data), `"author_key":"`) || !strings.Contains(string(data), "@someone") ||
		!strings.Contains(string(data), "UCfakeADMINAUTHOR0000001") {
		t.Errorf("an export keeps the author's ID and name, with the key beside them:\n%s", data)
	}
	if err := privacyAuditCmd(ctx, pool, quietLog, &out); err != nil {
		t.Fatal(err)
	}
}

// The scheduler refuses an outbox keep under an hour, and a stretch or a
// discovery pace out of range, before it starts anything.
func TestSchedulerRefusesBadFlags(t *testing.T) {
	for _, args := range [][]string{
		{"-outbox-keep=30m"},
		{"-min-stretch=9"},
		{"-target-use=0.4"},
		{"-target-use=1.01"},
		{"-target-use=NaN"},
		{"-candidate-checks-per-day=-1"},
		{"-candidate-checks-per-day=20001"},
		{"-follow-per-day=-1"},
		{"-follow-min-score=1.1"},
		{"-follow-min-score=-0.1"},
		{"-follow-owner-share=1.1"},
		{"-follow-owner-share=-0.1"},
	} {
		if err := schedulerCmd(context.Background(), nil, quietLog, append([]string{"-metrics-addr="}, args...)); err == nil {
			t.Errorf("scheduler %v: want a refusal", args)
		}
	}
}

// The scheduler's planner works with the share it was given.
func TestSchedulerPlansWithTargetUse(t *testing.T) {
	pool := dbtest.New(t)
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	others := "metrics,candidate checks,channel following,partitions,rearm,search terms,API data expiry,commenter graph,privacy audit," +
		"suppression list copy,archive,archive scrub,raw scrub,erasure answers,retention,database size,coverage roll-up," +
		"comment coverage catch-up,outbox prune,keyword variants,keyword list,keyword suggestions,foreign channels,facebook discovery,enrichment order,tiers"
	done := make(chan error, 1)
	go func() {
		done <- schedulerCmd(ctx, pool, quietLog, []string{"-metrics-addr=", "-target-use=0.85", "-pause-tasks=" + others})
	}()
	var use float64
	for use == 0 {
		select {
		case err := <-done:
			t.Fatalf("the scheduler stopped before a plan: %v", err)
		case <-time.After(50 * time.Millisecond):
		}
		_ = pool.QueryRow(ctx, `SELECT (detail->>'target_use')::float8 FROM capacity_reports`).Scan(&use)
	}
	cancel()
	if err := <-done; err != nil {
		t.Error(err)
	}
	if use != 0.85 {
		t.Errorf("planned with %v of the IPs' limit, want 0.85", use)
	}
}

// The re-mark counts first; it stores with -apply, and sends events only with
// -events too.
func TestKeywordsRemarkCommand(t *testing.T) {
	pool := dbtest.New(t)
	ctx := context.Background()
	if _, err := kwstore.ImportSeed(ctx, pool); err != nil {
		t.Fatal(err)
	}
	if _, err := pool.Exec(ctx, `INSERT INTO channels (id) VALUES ('UCfakeREMARK000000000001')`); err != nil {
		t.Fatal(err)
	}
	if _, err := pool.Exec(ctx, `INSERT INTO videos (id, channel_id, kind, title, relevant, published_at)
		VALUES ('fakeRMK1', 'UCfakeREMARK000000000001', 'video', 'Baghdad', false, now()),
			('fakeRMK2', 'UCfakeREMARK000000000001', 'video', 'Baghdad', false, now() - interval '60 days')`); err != nil {
		t.Fatal(err)
	}
	for _, c := range []struct {
		args           []string
		says           string
		relevant, sent int
	}{
		{nil, "1 would change; nothing was stored", 0, 0},
		{[]string{"-days", "0"}, "2 would change; nothing was stored", 0, 0},
		{[]string{"-apply"}, "1 changed, 0 events written", 1, 0},
		{[]string{"-days", "0", "-apply", "-events"}, "1 changed, 1 events written", 2, 1},
		{[]string{"-days", "0"}, "0 would change", 2, 1},
	} {
		var out strings.Builder
		if err := keywordsCmd(ctx, pool, &out, append([]string{"remark"}, c.args...)); err != nil {
			t.Fatal(err)
		}
		var relevant, events int
		if err := pool.QueryRow(ctx, `SELECT (SELECT count(*) FROM videos WHERE relevant), (SELECT count(*) FROM event_outbox)`).Scan(&relevant, &events); err != nil {
			t.Fatal(err)
		}
		if !strings.Contains(out.String(), c.says) || relevant != c.relevant || events != c.sent {
			t.Errorf("%v: %d about Iraq, %d events, want %d and %d; it says\n%s", c.args, relevant, events, c.relevant, c.sent, out.String())
		}
	}
	for _, args := range [][]string{{"-events"}, {"-days", "-1"}, {"something"}} {
		if err := keywordsCmd(ctx, pool, io.Discard, append([]string{"remark"}, args...)); err == nil {
			t.Errorf("%v must be refused", args)
		}
	}
}

// The mounted variants list is imported when it changes, and not again
// while it stays the same; a missing file is nothing to do.
func TestImportVariantsFile(t *testing.T) {
	pool := dbtest.New(t)
	ctx := context.Background()
	path := filepath.Join(t.TempDir(), "variants.txt")
	if res, err := importVariantsFile(ctx, pool, path); err != nil || res.Added != 0 {
		t.Fatalf("no file: %+v %v", res, err)
	}
	_ = os.WriteFile(path, []byte("Fake Label\tfakespelling\n"), 0o600)
	if res, err := importVariantsFile(ctx, pool, path); err != nil || res.Added != 1 || res.NewKeywords != 1 {
		t.Fatalf("first import: %+v %v", res, err)
	}
	if _, err := pool.Exec(ctx, `DELETE FROM keyword_variants WHERE source = 'list'`); err != nil {
		t.Fatal(err)
	}
	if res, err := importVariantsFile(ctx, pool, path); err != nil || res.Added != 0 {
		t.Fatalf("unchanged file: %+v %v", res, err)
	}
	_ = os.WriteFile(path, []byte("Fake Label\tfakespelling\nFake Label\tfakeother\n"), 0o600)
	if res, err := importVariantsFile(ctx, pool, path); err != nil || res.Added != 2 {
		t.Fatalf("changed file: %+v %v", res, err)
	}
}

// The mounted shared keyword list is imported when it changes; no file (no
// list yet) is nothing to do.
func TestImportKeywordList(t *testing.T) {
	pool := dbtest.New(t)
	ctx := context.Background()
	path := filepath.Join(t.TempDir(), "keywords.tsv")
	if res, err := importKeywordList(ctx, pool, path); err != nil || res != (kwstore.ListResult{}) {
		t.Fatalf("no file: %+v %v", res, err)
	}
	_ = os.WriteFile(path, []byte("Fakeplace\ten\nفيكبليس\tar\tfakeplace\n"), 0o600)
	if res, err := importKeywordList(ctx, pool, path); err != nil || res.Added != 2 || res.NewKeywords != 1 {
		t.Fatalf("first import: %+v %v", res, err)
	}
	if res, err := importKeywordList(ctx, pool, path); err != nil || res != (kwstore.ListResult{}) {
		t.Fatalf("unchanged file: %+v %v", res, err)
	}
	_ = os.WriteFile(path, []byte("Fakeplace\ten\nفيكبليس\tar\tfakeplace\nFake Other\ten\n"), 0o600)
	if res, err := importKeywordList(ctx, pool, path); err != nil || res.Added != 1 || res.NewKeywords != 1 {
		t.Fatalf("changed file: %+v %v", res, err)
	}
	if res, err := importKeywordList(ctx, pool, ""); err != nil || res != (kwstore.ListResult{}) {
		t.Fatalf("no path: %+v %v", res, err)
	}
}
