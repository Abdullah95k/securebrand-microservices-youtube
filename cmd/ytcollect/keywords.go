package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"strconv"
	"strings"
	"text/tabwriter"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/Abdullah95k/securebrand-microservices-youtube/internal/kwstore"
	"github.com/Abdullah95k/securebrand-microservices-youtube/internal/suggest"
	"github.com/Abdullah95k/securebrand-microservices-youtube/internal/writer"
)

func deref(s *string) string {
	if s == nil {
		return ""
	}
	return *s
}

const keywordsUsage = `Usage:
  ytcollect keywords import-seed            add or update the built-in place names
  ytcollect keywords import-variants FILE   add spellings from a plain list: "label<TAB>spelling[<TAB>kind]" per line
  ytcollect keywords import-list FILE       add the platform's shared keyword list: "term<TAB>language[<TAB>group]" per line
  ytcollect keywords list
  ytcollect keywords add -kind brand|person|org|topic|hashtag|place|term [-ambiguous] [-no-search]
                         [-variants "spelling|spelling"] [-note TEXT] <label>
  ytcollect keywords set [-active=true|false] [-ambiguous=true|false] [-search=true|false]
                         [-variants "spelling|spelling"] <id>
  ytcollect keywords remove <id>             (your own keywords; seed and shared-list keywords are switched off with set)
  ytcollect keywords suggestions             what the system suggests (mined daily), best first
  ytcollect keywords accept <suggestion id>  turn a suggestion into a keyword
  ytcollect keywords reject <suggestion id>  reject it for good (and switch it off if it was activated)
  ytcollect keywords precision               how often each keyword's matches are confirmed; low ones are flagged
  ytcollect keywords remark [-days N] [-apply [-events]]
                                             after the keywords changed: how many stored videos and posts of the last N
                                             days (28; 0: all) would be marked otherwise; -apply: store the marks;
                                             -events: and send an event for each one changed. No request to YouTube

Your own keywords are stored only in the database, never in the repo.
`

func keywordsCmd(ctx context.Context, pool *pgxpool.Pool, out io.Writer, args []string) error {
	if len(args) == 0 {
		return errors.New(keywordsUsage)
	}
	sub, args := args[0], args[1:]
	fs := flag.NewFlagSet("keywords "+sub, flag.ContinueOnError)
	kind := fs.String("kind", "", "what the keyword names")
	variants := fs.String("variants", "", "spellings separated by |")
	note := fs.String("note", "", "a note for you")
	lang := fs.String("lang", "", "languages of the spellings, e.g. ar,ckb,en")
	noSearch := fs.Bool("no-search", false, "match only; never used as a search term")
	var ambiguous bool
	var active, amb, search optBool
	var days int
	var apply, events bool
	if sub == "remark" {
		fs.IntVar(&days, "days", 28, "published in the last N days; 0: all")
		fs.BoolVar(&apply, "apply", false, "store the new marks (without it they are only counted)")
		fs.BoolVar(&events, "events", false, "with -apply: send an event for each video and post changed; without it, its next reading sends it")
	}
	if sub == "set" {
		fs.Var(&active, "active", "true or false")
		fs.Var(&amb, "ambiguous", "true or false")
		fs.Var(&search, "search", "true or false")
	} else {
		fs.BoolVar(&ambiguous, "ambiguous", false, "needs a second keyword before a match counts")
	}
	if err := fs.Parse(args); err != nil {
		return err
	}
	split := func(s string) []string {
		var vs []string
		for _, v := range strings.Split(s, "|") {
			if v = strings.TrimSpace(v); v != "" {
				vs = append(vs, v)
			}
		}
		return vs
	}
	switch sub {
	case "import-variants":
		if fs.NArg() != 1 {
			return errors.New(keywordsUsage)
		}
		f, err := os.Open(fs.Arg(0))
		if err != nil {
			return err
		}
		defer f.Close()
		res, err := kwstore.ImportVariants(ctx, pool, f)
		if err == nil {
			fmt.Fprintf(out, "%d spellings added, %d new keywords, %d lines skipped\n", res.Added, res.NewKeywords, res.Skipped)
		}
		return err
	case "import-list":
		if fs.NArg() != 1 {
			return errors.New(keywordsUsage)
		}
		f, err := os.Open(fs.Arg(0))
		if err != nil {
			return err
		}
		defer f.Close()
		res, err := kwstore.ImportList(ctx, pool, f)
		if err == nil {
			fmt.Fprintf(out, "%d spellings added, %d new keywords, %d lines skipped\n", res.Added, res.NewKeywords, res.Skipped)
		}
		return err
	case "import-seed":
		n, err := kwstore.ImportSeed(ctx, pool)
		if err == nil {
			fmt.Fprintf(out, "%d seed keywords imported or updated\n", n)
		}
		return err
	case "list":
		kws, err := kwstore.List(ctx, pool)
		if err != nil {
			return err
		}
		tw := tabwriter.NewWriter(out, 0, 2, 2, ' ', 0)
		fmt.Fprintln(tw, "ID\tLABEL\tKIND\tSOURCE\tACTIVE\tSEARCHED\tAMBIGUOUS\tSPELLINGS")
		for _, k := range kws {
			fmt.Fprintf(tw, "%d\t%s\t%s\t%s\t%v\t%v\t%v\t%s\n", k.ID, k.Label, k.Kind, k.Source, k.Active, k.Searched, k.Ambiguous,
				strings.Join(k.Variants, " | "))
		}
		if err := tw.Flush(); err != nil {
			return err
		}
		fmt.Fprintf(out, "%d keyword(s)\n", len(kws))
		return nil
	case "add":
		if fs.NArg() != 1 {
			return errors.New(keywordsUsage)
		}
		id, err := kwstore.Add(ctx, pool, kwstore.New{Label: fs.Arg(0), Kind: *kind, Variants: split(*variants), Lang: *lang,
			Ambiguous: ambiguous, NoSearch: *noSearch, Note: *note})
		if err == nil {
			fmt.Fprintf(out, "keyword %d added; workers use it within a minute\n", id)
		}
		return err
	case "set":
		if fs.NArg() != 1 {
			return errors.New(keywordsUsage)
		}
		id, err := strconv.ParseInt(fs.Arg(0), 10, 64)
		if err != nil {
			return errors.New(keywordsUsage)
		}
		return kwstore.Update(ctx, pool, id, kwstore.Change{Active: active.p, Ambiguous: amb.p, Searched: search.p,
			Variants: split(*variants), Lang: *lang})
	case "remove":
		if fs.NArg() != 1 {
			return errors.New(keywordsUsage)
		}
		id, err := strconv.ParseInt(fs.Arg(0), 10, 64)
		if err != nil {
			return errors.New(keywordsUsage)
		}
		return kwstore.Remove(ctx, pool, id)
	case "suggestions":
		rows, err := pool.Query(ctx, `SELECT id, term, score, status, evidence->>'relevant', evidence->>'all',
				round((evidence->>'times')::numeric, 1)::text, evidence->>'trending'
			FROM keyword_suggestions ORDER BY status = 'new' DESC, score DESC LIMIT 100`)
		if err != nil {
			return err
		}
		defer rows.Close()
		tw := tabwriter.NewWriter(out, 0, 2, 2, ' ', 0)
		fmt.Fprintln(tw, "ID	TERM	SCORE	STATUS	ITEMS OF IRAQI CHANNELS	ALL ITEMS	TIMES AS FREQUENT THERE	TRENDING")
		for rows.Next() {
			var id int64
			var term, status string
			var score float32
			var rel, all, times, trend *string
			if err := rows.Scan(&id, &term, &score, &status, &rel, &all, &times, &trend); err != nil {
				return err
			}
			fmt.Fprintf(tw, "%d\t%s\t%.2f\t%s\t%s\t%s\t%s\t%s\n", id, term, score, status, deref(rel), deref(all), deref(times), deref(trend))
		}
		return tw.Flush()
	case "accept", "reject":
		if fs.NArg() != 1 {
			return errors.New(keywordsUsage)
		}
		id, err := strconv.ParseInt(fs.Arg(0), 10, 64)
		if err != nil {
			return errors.New(keywordsUsage)
		}
		if sub == "accept" {
			return suggest.Accept(ctx, pool, id)
		}
		return suggest.Reject(ctx, pool, id)
	case "remark":
		if fs.NArg() != 0 || days < 0 || events && !apply {
			return errors.New(keywordsUsage)
		}
		return remarkCmd(ctx, pool, out, days, apply, events)
	case "precision":
		ps, err := suggest.MeasurePrecision(ctx, pool, time.Now())
		if err != nil {
			return err
		}
		tw := tabwriter.NewWriter(out, 0, 2, 2, ' ', 0)
		fmt.Fprintln(tw, "KEYWORD\tMATCHES (30 DAYS)\tCONFIRMED\tSHARE\tREVIEW")
		for _, p := range ps {
			flag := ""
			if p.Low {
				flag = "low precision: consider marking it ambiguous"
			}
			fmt.Fprintf(tw, "%s\t%d\t%d\t%.0f%%\t%s\n", p.Label, p.Matches, p.Confirmed, p.Share*100, flag)
		}
		return tw.Flush()
	}
	return errors.New(keywordsUsage)
}

// remarkCmd marks the stored videos and posts anew, or counts what that
// would change.
func remarkCmd(ctx context.Context, pool *pgxpool.Pool, out io.Writer, days int, apply, events bool) error {
	live := &kwstore.Live{}
	if _, err := live.Refresh(ctx, pool); err != nil {
		return err
	}
	p := writer.RemarkPlan{Apply: apply, Events: events, Pause: 200 * time.Millisecond}
	if days > 0 {
		p.Since = time.Now().Add(-time.Duration(days) * 24 * time.Hour)
	}
	marks, sent, err := (&writer.Writer{Pool: pool, KW: live}).Remark(ctx, p)
	if err != nil {
		return err
	}
	tw := tabwriter.NewWriter(out, 0, 2, 2, ' ', 0)
	fmt.Fprintln(tw, "\tPUBLISHED\tREAD\tNO LONGER ABOUT IRAQ\tABOUT IRAQ NOW\tOTHER KEYWORDS ONLY")
	var changed int64
	for _, m := range marks {
		changed += m.Changed()
		if m.Read > 0 {
			fmt.Fprintf(tw, "%s\t%s\t%d\t%d\t%d\t%d\n", m.Kind, m.Age, m.Read, m.Lost, m.New, m.Words)
		}
	}
	if err := tw.Flush(); err != nil {
		return err
	}
	if !apply {
		fmt.Fprintf(out, "%d would change; nothing was stored (-apply stores them)\n", changed)
		return nil
	}
	fmt.Fprintf(out, "%d changed, %d events written\n", changed, sent)
	return nil
}

// optBool is a flag that stays nil unless given.
type optBool struct{ p *bool }

func (o *optBool) String() string {
	if o.p == nil {
		return ""
	}
	return strconv.FormatBool(*o.p)
}

func (o *optBool) Set(s string) error {
	v, err := strconv.ParseBool(s)
	if err != nil {
		return err
	}
	o.p = &v
	return nil
}

func (o *optBool) IsBoolFlag() bool { return true }
