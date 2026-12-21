// File to_proto.go provides outbound-only ToProto serialization helpers mapping
// pure domain Question entities onto flowsk.question.v1 Protobuf messages.
package question

import (
	"time"

	"github.com/google/uuid"
	flowsk_question_pb "github.com/mindmain/flowsk/gen/go/flowsk/question/v1"
	"google.golang.org/protobuf/types/known/timestamppb"
)

// ToProto translates a pure domain Question Status into its wire-level
// flowsk.question.v1.QuestionStatus enum value.
func (s Status) ToProto() flowsk_question_pb.QuestionStatus {
	switch s {
	case StatusOpen:
		return flowsk_question_pb.QuestionStatus_QUESTION_STATUS_OPEN
	case StatusSubmitted:
		return flowsk_question_pb.QuestionStatus_QUESTION_STATUS_SUBMITTED
	case StatusAnswered:
		return flowsk_question_pb.QuestionStatus_QUESTION_STATUS_ANSWERED
	case StatusDismissed:
		return flowsk_question_pb.QuestionStatus_QUESTION_STATUS_DISMISSED
	default:
		return flowsk_question_pb.QuestionStatus_QUESTION_STATUS_UNSPECIFIED
	}
}

// ToProto translates a pure domain Question AnswerMode into its wire-level
// flowsk.question.v1.QuestionAnswerMode enum value.
func (m AnswerMode) ToProto() flowsk_question_pb.QuestionAnswerMode {
	switch m {
	case AnswerModeText:
		return flowsk_question_pb.QuestionAnswerMode_QUESTION_ANSWER_MODE_TEXT
	case AnswerModeSingleSelect:
		return flowsk_question_pb.QuestionAnswerMode_QUESTION_ANSWER_MODE_SINGLE_SELECT
	case AnswerModeMultiSelect:
		return flowsk_question_pb.QuestionAnswerMode_QUESTION_ANSWER_MODE_MULTI_SELECT
	default:
		return flowsk_question_pb.QuestionAnswerMode_QUESTION_ANSWER_MODE_TEXT
	}
}

// ToProto serializes a pure domain Question aggregate into its wire-level
// flowsk.question.v1.Question Protobuf message.
//
// Architectural Invariant (`ocinsh-connectrpc-go-service`):
//   - Safely returns nil when invoked on a nil *Question receiver.
//   - Domain models define outbound `ToProto()` mappers only; generic
//     `FromProto()` constructors are strictly prohibited.
func (q *Question) ToProto() *flowsk_question_pb.Question {
	if q == nil {
		return nil
	}
	taskIDs := make([]string, 0, len(q.TaskIDs))
	for _, tid := range q.TaskIDs {
		if tid != uuid.Nil {
			taskIDs = append(taskIDs, tid.String())
		}
	}
	if len(taskIDs) == 0 && q.TaskID != nil && *q.TaskID != uuid.Nil {
		taskIDs = append(taskIDs, q.TaskID.String())
	}
	opts := make([]*flowsk_question_pb.QuestionOption, 0, len(q.Options))
	for _, opt := range q.Options {
		opts = append(opts, &flowsk_question_pb.QuestionOption{
			Id:          opt.ID,
			Label:       opt.Label,
			Description: opt.Description,
			Recommended: opt.Recommended,
		})
	}
	selected := make([]string, len(q.SelectedOptionIDs))
	copy(selected, q.SelectedOptionIDs)
	mode := q.AnswerMode
	if mode == "" {
		mode = AnswerModeText
	}
	allowCustom := q.AllowCustomAnswer
	if mode == AnswerModeText {
		allowCustom = true
	}

	extReplies := make([]*flowsk_question_pb.QuestionExternalReply, 0, len(q.ExternalReplies))
	for _, rep := range q.ExternalReplies {
		extReplies = append(extReplies, &flowsk_question_pb.QuestionExternalReply{
			Id:         rep.ID,
			AuthorId:   rep.AuthorID,
			AuthorName: rep.AuthorName,
			Body:       rep.Body,
			CreatedAt:  timeToProto(rep.CreatedAt),
			IsSelf:     rep.IsSelf,
		})
	}

	return &flowsk_question_pb.Question{
		Id:                   uuidToString(q.ID),
		WorkspaceId:          uuidToString(q.WorkspaceID),
		ProjectId:            uuidToString(q.ProjectID),
		ObjectiveId:          uuidPtrToStringPtr(q.ObjectiveID),
		TaskId:               uuidPtrToStringPtr(q.TaskID),
		TaskIds:              taskIDs,
		Identifier:           q.Identifier,
		SequenceNumber:       q.SequenceNumber,
		Title:                q.Title,
		Context:              q.Context,
		Status:               q.Status.ToProto(),
		PriorityRank:         q.PriorityRank,
		AnswerMode:           mode.ToProto(),
		Options:              opts,
		AllowCustomAnswer:    allowCustom,
		SelectedOptionIds:    selected,
		Answer:               q.Answer,
		AskedByActorId:       uuidToString(q.AskedByActorID),
		AnsweredByActorId:    uuidPtrToStringPtr(q.AnsweredByActorID),
		AnsweredAt:           timePtrToProto(q.AnsweredAt),
		SubmittedAt:          timePtrToProto(q.SubmittedAt),
		SubmittedNote:        q.SubmittedNote,
		ExternalProvider:     q.ExternalProvider,
		ExternalTaskId:       q.ExternalTaskID,
		ExternalCommentId:    q.ExternalCommentID,
		ExternalCommentUrl:   q.ExternalCommentURL,
		ExternalReplies:      extReplies,
		ExternalLastSyncedAt: timePtrToProto(q.ExternalLastSyncedAt),
		GitBranch:            q.GitBranch,
		CreatedAt:            timeToProto(q.CreatedAt),
		UpdatedAt:            timeToProto(q.UpdatedAt),
	}
}

func uuidToString(id uuid.UUID) string {
	if id == uuid.Nil {
		return ""
	}
	return id.String()
}

func uuidPtrToStringPtr(id *uuid.UUID) *string {
	if id == nil || *id == uuid.Nil {
		return nil
	}
	s := id.String()
	return &s
}

func timeToProto(t time.Time) *timestamppb.Timestamp {
	if t.IsZero() {
		return nil
	}
	return timestamppb.New(t.UTC())
}

func timePtrToProto(t *time.Time) *timestamppb.Timestamp {
	if t == nil || t.IsZero() {
		return nil
	}
	return timestamppb.New(t.UTC())
}
