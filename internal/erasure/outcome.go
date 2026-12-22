package erasure

// yts's answer to each erasure request (lifecycle.erasure_outcomes.v1,
// contracts v1.15.0): our staff see from it that a person's data is gone.
// It is given once, and only once, the request is finished everywhere:
//   - both passes ran (the request is "done");
//   - every event up to the end of the second pass is sent, among them the
//     records published again and the account's tombstone;
//   - the raw scrub has since read every file under yts/keep/;
//   - every archived part has been scrubbed since;
//   - the webhook event that names the account is delivered and redacted.
//
// Raw files under yts/30d/ are not waited for: the bucket deletes them
// within 30 days (the owner, 22 December). A request only recorded has no
// answer: no answer always means "not yet".

import (
	"context"
	"fmt"
	"strings"
	"time"

	"github.com/abdullah95k/securebrand-contracts/conformance"
	lifecyclev1 "github.com/abdullah95k/securebrand-contracts/gen/go/securebrand/lifecycle/v1"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	"google.golang.org/protobuf/types/known/timestamppb"

	"github.com/Abdullah95k/securebrand-microservices-youtube/internal/outbox"
	"github.com/Abdullah95k/securebrand-microservices-youtube/internal/privacy"
	"github.com/Abdullah95k/securebrand-microservices-youtube/internal/rawscrub"
)

// Answer puts the answer to every finished request not answered yet in the
// outbox, and returns how many. rawBucket: raw files are kept, so the raw
// scrub has to have read them. The scheduler runs it every 5 minutes.
func Answer(ctx context.Context, pool *pgxpool.Pool, rawBucket bool, now time.Time) (int, error) {
	var rawRead *time.Time // nil: no raw files
	if rawBucket {
		t, err := rawscrub.AllRead(ctx, pool)
		if err != nil {
			return 0, err
		}
		rawRead = &t
	}
	n := 0
	err := pgx.BeginFunc(ctx, pool, func(tx pgx.Tx) error {
		// An event the contract refused stays unsent: one about this
		// account (it carries the replacement) holds the answer back,
		// another's doesn't.
		rows, err := tx.Query(ctx, `UPDATE erasure_requests r
			SET outcome = CASE WHEN r.held IS FALSE THEN $2 ELSE $3 END, outcome_at = $4
			WHERE r.source = 'contract' AND r.status = 'done' AND r.outcome_at IS NULL AND r.request_ref <> ''
				AND NOT EXISTS (SELECT 1 FROM event_outbox e WHERE e.published_at IS NULL AND e.id <= r.outbox_mark
					AND (e.failure IS NULL OR e.kind = $5 OR e.payload->>'channel_id' = r.replacement OR e.payload->>'author_id' = r.replacement))
				AND ($1::timestamptz IS NULL OR r.done_at < $1)
				AND NOT EXISTS (SELECT 1 FROM archive_index a JOIN suppression_list s ON a.scrubbed_at <= s.created_at WHERE s.request_id = r.id)
				AND NOT EXISTS (SELECT 1 FROM webhook_events w WHERE w.type = 'erasure' AND w.entity_id = 'erasure:' || r.id AND NOT (w.payload ? 'redacted'))
			RETURNING r.request_ref, r.outcome`,
			rawRead, outbox.OutcomeNothingHeld, outbox.OutcomeDone, now, outbox.KindTombstone)
		if err != nil {
			return err
		}
		type answer struct{ Ref, Outcome string }
		answers, err := pgx.CollectRows(rows, pgx.RowToStructByPos[answer])
		if err != nil {
			return err
		}
		ev := outbox.New(ctx, now)
		for _, a := range answers {
			if err := ev.ErasureOutcome(ctx, tx, a.Ref, a.Outcome); err != nil {
				return err
			}
		}
		n = len(answers)
		return nil
	})
	if err != nil {
		return 0, fmt.Errorf("erasure: answering: %w", err)
	}
	return n, nil
}

// answerable reports whether ref can key an answer: the contract takes it,
// and it holds neither the account's ID nor its replacement (an answer
// never names them).
func answerable(ref, subject, replacement string) bool {
	for _, id := range []string{subject, strings.TrimPrefix(replacement, privacy.ReplacementPrefix)} {
		if id != "" && strings.Contains(ref, id) {
			return false
		}
	}
	return conformance.ErasureOutcome(&lifecyclev1.ErasureOutcome{EventId: "check", RequestId: ref, Service: "yts", Platform: Platform,
		SubjectType: lifecyclev1.SubjectType_SUBJECT_TYPE_ACCOUNT, Result: lifecyclev1.ErasureResult_ERASURE_RESULT_DONE,
		FinishedAt: timestamppb.Now()}, conformance.Options{Production: true}) == nil
}
