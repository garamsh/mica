package v1alpha2

import (
	"errors"

	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

var codeOfKind = map[OutcomeKind]codes.Code{
	OutcomeKind_OUTCOME_KIND_REJECTED:            codes.InvalidArgument,
	OutcomeKind_OUTCOME_KIND_NOT_FOUND:           codes.NotFound,
	OutcomeKind_OUTCOME_KIND_CONFLICT:            codes.AlreadyExists,
	OutcomeKind_OUTCOME_KIND_PRECONDITION_FAILED: codes.FailedPrecondition,
	OutcomeKind_OUTCOME_KIND_UNSUPPORTED:         codes.Unimplemented,
	OutcomeKind_OUTCOME_KIND_FAILED:              codes.Internal,
	OutcomeKind_OUTCOME_KIND_EXHAUSTED:           codes.ResourceExhausted,
}

// NewError returns the error that ends a call in the given non-success
// outcome kind, carrying the reason as a Failure detail.
func NewError(kind OutcomeKind, reason string) error {
	code, ok := codeOfKind[kind]
	if !ok {
		code = codes.Unknown
	}
	st := status.New(code, reason)
	withDetail, err := st.WithDetails(&Failure{Kind: kind, Reason: reason})
	if err != nil {
		return st.Err()
	}
	return withDetail.Err()
}

// NewStaleVolume returns the failed-precondition error that refuses a restore
// whose claim volume is not the disk the snapshot recorded, naming the volume.
func NewStaleVolume(reason, volume string) error {
	st := status.New(codes.FailedPrecondition, reason)
	withDetail, err := st.WithDetails(&Failure{Kind: OutcomeKind_OUTCOME_KIND_PRECONDITION_FAILED, Reason: reason, StaleVolume: volume})
	if err != nil {
		return st.Err()
	}
	return withDetail.Err()
}

// StaleVolume returns the claim volume the Failure detail of the error names,
// and whether it names one.
func StaleVolume(err error) (string, bool) {
	var withStatus interface{ GRPCStatus() *status.Status }
	if err == nil || !errors.As(err, &withStatus) {
		return "", false
	}
	for _, detail := range withStatus.GRPCStatus().Details() {
		if failure, ok := detail.(*Failure); ok && failure.GetStaleVolume() != "" {
			return failure.GetStaleVolume(), true
		}
	}
	return "", false
}

// NewFileChanged returns the failed error that ends a Read file whose file's
// content changed while it was read.
func NewFileChanged(reason string) error {
	st := status.New(codes.Internal, reason)
	withDetail, err := st.WithDetails(&Failure{Kind: OutcomeKind_OUTCOME_KIND_FAILED, Reason: reason, FileChanged: true})
	if err != nil {
		return st.Err()
	}
	return withDetail.Err()
}

// FileChanged reports whether the error ended a Read file because the file's
// content changed while it was read.
func FileChanged(err error) bool {
	var withStatus interface{ GRPCStatus() *status.Status }
	if err == nil || !errors.As(err, &withStatus) {
		return false
	}
	for _, detail := range withStatus.GRPCStatus().Details() {
		if failure, ok := detail.(*Failure); ok && failure.GetFileChanged() {
			return true
		}
	}
	return false
}

// NewOutputGone returns the failed-precondition error that answers a read of
// exec output before the earliest offset still held, carrying that offset as
// an OutputGone detail beside the Failure.
func NewOutputGone(reason string, earliest uint64) error {
	st := status.New(codes.FailedPrecondition, reason)
	withDetails, err := st.WithDetails(
		&Failure{Kind: OutcomeKind_OUTCOME_KIND_PRECONDITION_FAILED, Reason: reason},
		&OutputGone{EarliestOffset: earliest},
	)
	if err != nil {
		return st.Err()
	}
	return withDetails.Err()
}

// EarliestOffset returns the earliest offset an OutputGone detail of the error
// names, and whether the error carries one.
func EarliestOffset(err error) (uint64, bool) {
	var withStatus interface{ GRPCStatus() *status.Status }
	if err == nil || !errors.As(err, &withStatus) {
		return 0, false
	}
	for _, detail := range withStatus.GRPCStatus().Details() {
		if gone, ok := detail.(*OutputGone); ok {
			return gone.GetEarliestOffset(), true
		}
	}
	return 0, false
}

// KindOf returns the outcome kind an error ended a call in: SUCCESS for nil,
// the Failure detail's kind when the status carries one, otherwise the kind
// the status code maps to, and UNSPECIFIED for a code with no kind.
func KindOf(err error) OutcomeKind {
	if err == nil {
		return OutcomeKind_OUTCOME_KIND_SUCCESS
	}
	var withStatus interface{ GRPCStatus() *status.Status }
	if !errors.As(err, &withStatus) {
		return OutcomeKind_OUTCOME_KIND_UNSPECIFIED
	}
	st := withStatus.GRPCStatus()
	for _, detail := range st.Details() {
		if failure, ok := detail.(*Failure); ok {
			return failure.GetKind()
		}
	}
	for kind, code := range codeOfKind {
		if code == st.Code() {
			return kind
		}
	}
	return OutcomeKind_OUTCOME_KIND_UNSPECIFIED
}
