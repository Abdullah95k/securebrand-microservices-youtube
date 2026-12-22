package contract

import (
	"fmt"
	"time"

	lifecyclev1 "github.com/abdullah95k/securebrand-contracts/gen/go/securebrand/lifecycle/v1"
	"google.golang.org/protobuf/types/known/timestamppb"

	"github.com/Abdullah95k/securebrand-microservices-youtube/internal/outbox"
)

// TopicErasureOutcome is where each service answers an erasure request
// (compacted, contracts v1.15.0): the portal shows from it that a person's
// data is gone.
const TopicErasureOutcome = "lifecycle.erasure_outcomes.v1"

// erasureOutcome is yts's answer to one erasure request, keyed
// "<request_id>:yts". It never names the account or its replacement.
func (b *builder) erasureOutcome() ([]Message, error) {
	var o struct {
		RequestID  string    `json:"request_id"`
		Outcome    string    `json:"outcome"`
		FinishedAt time.Time `json:"finished_at"`
	}
	if err := b.decode(&o); err != nil {
		return nil, err
	}
	key := o.RequestID + ":yts"
	m := &lifecyclev1.ErasureOutcome{EventId: eventID("erasure_outcome", key, o.FinishedAt.UnixMicro()), RequestId: o.RequestID,
		Service: "yts", Platform: Platform, SubjectType: lifecyclev1.SubjectType_SUBJECT_TYPE_ACCOUNT, FinishedAt: timestamppb.New(o.FinishedAt)}
	switch o.Outcome {
	case outbox.OutcomeDone:
		m.Result = lifecyclev1.ErasureResult_ERASURE_RESULT_DONE
	case outbox.OutcomeNothingHeld:
		m.Result = lifecyclev1.ErasureResult_ERASURE_RESULT_NOTHING_HELD
	case outbox.OutcomeInvalid:
		m.Result, m.Reason = lifecyclev1.ErasureResult_ERASURE_RESULT_REFUSED, lifecyclev1.ErasureRefusal_ERASURE_REFUSAL_INVALID
	case outbox.OutcomeReplacementTaken:
		m.Result, m.Reason = lifecyclev1.ErasureResult_ERASURE_RESULT_REFUSED, lifecyclev1.ErasureRefusal_ERASURE_REFUSAL_REPLACEMENT_TAKEN
	default:
		return nil, fmt.Errorf("unknown erasure outcome %q", o.Outcome)
	}
	return []Message{{Topic: TopicErasureOutcome, Key: key, Msg: m}}, nil
}
