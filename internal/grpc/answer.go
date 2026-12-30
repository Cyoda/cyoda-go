package grpc

import (
	"context"
	"encoding/json"
	"fmt"
	"log/slog"
	"strings"

	"github.com/cyoda/cyoda-go-spi/strictjson"
	"github.com/cyoda/cyoda-go/internal/common"
	"github.com/cyoda/cyoda-go/internal/contract"
)

// reportedSuccess is the `success` flag of a calculation response, decoded so
// that the three states of the key stay apart: absent, present and null, and
// present and boolean.
//
// Absent is the schema's default. docs/cyoda/schema/common/BaseEvent.json
// declares the field optional with the default `true`, so a member that omits
// it has reported success; a member reporting a failure sends `success: false`.
// The literal null is neither: `null` is not a boolean, so it is not the
// default and not a flag, and an answer carrying it cannot be read at all.
//
// A `*bool` cannot express that — encoding/json leaves it nil for an absent key
// and for an explicit null alike. A type with an UnmarshalJSON method is
// instead handed the literal `null` to decode, which is what tells the two
// apart here. The three decoders resolve the flag through this one type, so
// ProcessingResponse.Success stays a plain bool that every reader downstream
// can trust, beside the Unreadable reason that marks the answer refused.
//
// The default stands in for a flag, never for a verdict: `matches` on a
// criteria response is kept absent (see criteriaAnswer) and an answer
// that cannot be read is still refused.
type reportedSuccess struct {
	present bool // the key was in the response at all
	null    bool // ... and carried the literal null rather than a boolean
	value   bool // ... and, when not null, the boolean it carried
}

// UnmarshalJSON records which of the three states the key was in.
func (s *reportedSuccess) UnmarshalJSON(data []byte) error {
	s.present = true
	if string(data) == "null" {
		s.null = true
		return nil
	}
	return strictjson.Decode(data, &s.value)
}

// succeeded reports whether the member reported success, the schema's default
// standing in for an absent key. An unreadable flag reports no success, so a
// reader that consults this alone fails closed.
func (s reportedSuccess) succeeded() bool {
	return !s.present || s.value
}

// unreadable reports whether the key carried the literal null.
func (s reportedSuccess) unreadable() bool {
	return s.null
}

// The client-safe reasons an answer is unreadable. All are this node's own
// fixed text: nothing a member sent is quoted back, and each says as much
// about what could not be read as it honestly can — the key, where one key is
// at fault — which is what a member's author needs to hear in the 400 the
// callout ends with. The decode error's shape goes to the log, never to the
// caller.
const (
	unreadableNullSuccess = "success was null"
	unreadableUndecodable = "the answer did not decode"
	unreadableOtherType   = "the answer was of another type"
	unreadableNoRequestID = "requestId was missing"
	unreadableRequestID   = "requestId was not the callout's"
)

// unreadableReason is the reason a decoded answer still cannot be read, or "".
func unreadableReason(s reportedSuccess) string {
	if s.unreadable() {
		return unreadableNullSuccess
	}
	return ""
}

// The answer types declare every member of their schema
// (EntityProcessorCalculationResponse, EntityCriteriaCalculationResponse,
// EntityFunctionCalculationResponse): the strict decode refuses any other,
// so a member missing here would make a valid answer unreadable.
// TestAnswerTypes_DeclareTheSchemaMembers keeps them in step with the
// generated types. They are not the generated types: a processor's payload
// data must reach the entity as the member's own bytes, which the generated
// type holds as interface{}; a null success must stay apart from an answer
// that does not decode, so the callout can say success was null; and the
// generated types refuse an answer without id or entityId, or a payload
// without type, which the server does not read.
type answerError struct {
	Code      string `json:"code"`
	Message   string `json:"message"`
	Retryable *bool  `json:"retryable"`
}

type processorAnswer struct {
	ID        string          `json:"id"`
	EntityID  string          `json:"entityId"`
	RequestID string          `json:"requestId"`
	Success   reportedSuccess `json:"success"`
	Error     *answerError    `json:"error"`
	Warnings  []string        `json:"warnings"`
	Payload   json.RawMessage `json:"payload"`
}

type criteriaAnswer struct {
	ID        string          `json:"id"`
	EntityID  string          `json:"entityId"`
	RequestID string          `json:"requestId"`
	Success   reportedSuccess `json:"success"`
	// A pointer: a response that says nothing about matches must arrive at
	// the callout saying nothing. Decoded into a bool it would arrive as "does
	// not match" — a verdict on a criterion that decides a transition,
	// invented here, which the callout could no longer refuse.
	Matches  *bool        `json:"matches"`
	Reason   string       `json:"reason"`
	Error    *answerError `json:"error"`
	Warnings []string     `json:"warnings"`
}

type functionAnswer struct {
	ID         string           `json:"id"`
	EntityID   string           `json:"entityId"`
	RequestID  string           `json:"requestId"`
	Success    reportedSuccess  `json:"success"`
	Result     *json.RawMessage `json:"result"`
	ResultKind *string          `json:"resultKind"`
	Error      *answerError     `json:"error"`
	Warnings   []string         `json:"warnings"`
}

// parseAnswer decodes an answer's payload and returns the request it names,
// "" when it names none. It never fails: an answer that does not decode, or
// whose type is not one of the three, comes back marked Unreadable, with the
// request id recovered on its own where the payload still gives one.
func parseAnswer(eventType string, payload json.RawMessage) (requestID string, resp *ProcessingResponse) {
	requestID, resp = decodeByType(eventType, payload)
	resp.EventType = eventType
	return requestID, resp
}

func decodeByType(eventType string, payload json.RawMessage) (requestID string, resp *ProcessingResponse) {
	switch eventType {
	case EntityProcessorCalculationResponse:
		var a processorAnswer
		if err := strictjson.Decode(payload, &a); err != nil {
			return undecodable(payload, err)
		}
		resp = commonAnswer(a.Success, a.Error, a.Warnings)
		resp.Payload = a.Payload
		return a.RequestID, resp
	case EntityCriteriaCalculationResponse:
		var a criteriaAnswer
		if err := strictjson.Decode(payload, &a); err != nil {
			return undecodable(payload, err)
		}
		resp = commonAnswer(a.Success, a.Error, a.Warnings)
		resp.Matches, resp.Reason = a.Matches, a.Reason
		return a.RequestID, resp
	case EntityFunctionCalculationResponse:
		var a functionAnswer
		if err := strictjson.Decode(payload, &a); err != nil {
			return undecodable(payload, err)
		}
		resp = commonAnswer(a.Success, a.Error, a.Warnings)
		if a.Result != nil {
			resp.Result = *a.Result
		}
		if a.ResultKind != nil {
			resp.ResultKind = *a.ResultKind
		}
		return a.RequestID, resp
	default:
		return "", &ProcessingResponse{Unreadable: unreadableOtherType}
	}
}

// commonAnswer holds what the three answers have in common.
func commonAnswer(success reportedSuccess, answerErr *answerError, warnings []string) *ProcessingResponse {
	resp := &ProcessingResponse{
		Success:    success.succeeded(),
		Unreadable: unreadableReason(success),
		Warnings:   warnings,
	}
	if answerErr != nil {
		resp.Error = answerErr.Message
		resp.Retryable = answerErr.Retryable
	}
	return resp
}

// undecodable is an answer that does not decode into the shape its event type
// promises. The request id is recovered from a decode narrow enough to survive
// whatever made the full one fail: encoding/json (v1), deliberately, because it
// reads the id from an answer the strict decode refused for a duplicate or
// misspelt member.
func undecodable(payload json.RawMessage, cause error) (string, *ProcessingResponse) {
	var ident struct {
		RequestID string `json:"requestId"`
	}
	if err := json.Unmarshal(payload, &ident); err != nil {
		ident.RequestID = ""
	}
	return ident.RequestID, &ProcessingResponse{Unreadable: unreadableUndecodable, decodeErr: cause}
}

// warnUndecodable logs why an answer did not decode, by the error's shape only:
// its text can quote a byte of the answer. eventType and requestID may be the
// cnode's own text and are bounded. An empty requestID means that nothing says
// which callout the answer was for.
func warnUndecodable(eventType, id, requestID string, cause error) {
	msg := "a compute member's answer did not decode"
	if requestID == "" {
		msg += ", and it names no request"
	}
	slog.Warn(msg, "pkg", "grpc", "type", boundMemberText(eventType),
		"memberId", id, "requestId", boundMemberText(requestID), "error", common.JSONErrorShape(cause))
}

// readAnswer decides what an answer that arrived means for its try: the mapped
// result, or a failure — Terminal when the answer cannot be read, MemberFailed
// when the cnode id reported one. It adds a readable answer's warnings to the
// diagnostics on ctx.
func (d *ProcessorDispatcher) readAnswer(ctx context.Context, call Callout, resp *ProcessingResponse, id string) (CalloutResult, *contract.CalloutFailure) {
	label, name := call.Kind.String(), call.Name

	// Read the answer before anything in it is believed. An answer whose
	// `success` is the literal null reports neither success nor failure,
	// and one whose content the callout's own mapResponse cannot make
	// sense of is no better: both are refused here, for all three kinds
	// alike, and nothing in either reaches the client — not a verdict, not
	// a payload, not a result, and not a warning. Trusting a member's text
	// out of an answer whose verdict has just been discarded would be
	// trusting the same answer twice over; what was wrong reaches the
	// client in the unreadable-answer message instead.
	//
	// The type comes first. An answer of another kind can decode and report
	// success, and carries nothing this callout asked for: read on, it would be
	// a success without data.
	if resp.EventType != call.answerType {
		resp = &ProcessingResponse{Unreadable: unreadableOtherType}
	}
	if resp.Unreadable != "" {
		return CalloutResult{}, memberResponseUnreadable(
			unreadableAnswerError{resp.Unreadable}, resp.Unreadable,
			label, name, id, call.RequestID)
	}
	// The reason and the failure text reach the state-machine audit trail,
	// which cannot hold U+0000 (PostgreSQL refuses it in jsonb), and a
	// criterion's reason is copied into later events too (FINISH's stop
	// reason, the functions of TRANSITION_MAKE and WORKFLOW_FOUND). So such
	// an answer is not read at all.
	if strings.ContainsRune(resp.Reason, 0) || strings.ContainsRune(resp.Error, 0) {
		return CalloutResult{}, memberResponseUnreadable(errMemberTextNUL, memberTextNULReason, label, name, id, call.RequestID)
	}
	// mapResponse reads what the answer says it did, which only an answer
	// reporting success has said. A member reporting a failure owes no
	// verdict, payload or result, and its answer is perfectly readable.
	var result CalloutResult
	if resp.Success {
		var err error
		if result, err = call.mapResponse(resp); err != nil {
			return CalloutResult{}, memberResponseUnreadable(err, mapResponseReason(err), label, name, id, call.RequestID)
		}
	}
	// The answer could be read, so its warnings are the member's own and
	// are surfaced, keyed by callout name so the client sees which callout
	// warned — including from a member that reported a failure, whose
	// warnings say what went wrong beside its message. Bounded here, where
	// the member's own text becomes the client's, in the same way and for
	// the same reason as its failure message below.
	kept := resp.Warnings
	if len(kept) > maxMemberWarnings {
		kept = kept[:maxMemberWarnings]
	}
	for _, w := range kept {
		common.AddWarning(ctx, fmt.Sprintf("%s %s: %s", label, name, boundMemberText(w)))
	}
	if len(resp.Warnings) > maxMemberWarnings {
		common.AddWarning(ctx, fmt.Sprintf("%s %s: further warnings from the compute member were omitted", label, name))
	}
	if !resp.Success {
		failure := &contract.CalloutFailure{Kind: contract.MemberFailed, Message: label + " returned failure", Retryable: resp.Retryable}
		if resp.Error != "" {
			failure.MemberText = boundMemberText(resp.Error)
			failure.Message = failure.MemberText
		}
		return CalloutResult{}, failure
	}
	slog.Debug("dispatch completed", "pkg", "grpc", "memberId", id, "label", label, "name", name, "requestId", call.RequestID)
	return result, nil
}
