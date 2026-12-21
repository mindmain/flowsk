// File to_proto.go provides nil-safe outbound Protobuf conversions for webhook
// domain aggregates targeting gen/go/flowsk/webhook/v1.
package webhook

import (
	flowsk_webhook_pb "github.com/mindmain/flowsk/gen/go/flowsk/webhook/v1"
	"google.golang.org/protobuf/types/known/timestamppb"
)

// ToProto converts ProjectConfig into its wire Protobuf message.
func (c ProjectConfig) ToProto() *flowsk_webhook_pb.ProjectWebhookConfig {
	out := &flowsk_webhook_pb.ProjectWebhookConfig{
		ProjectId:    c.ProjectID.String(),
		WorkspaceId:  c.WorkspaceID.String(),
		SigningToken: c.SigningToken,
	}
	if !c.CreatedAt.IsZero() {
		out.CreatedAt = timestamppb.New(c.CreatedAt.UTC())
	}
	if !c.UpdatedAt.IsZero() {
		out.UpdatedAt = timestamppb.New(c.UpdatedAt.UTC())
	}
	return out
}

// ToProto converts EventDescriptor into its wire Protobuf message.
func (d EventDescriptor) ToProto() *flowsk_webhook_pb.WebhookEventDescriptor {
	return &flowsk_webhook_pb.WebhookEventDescriptor{
		EventType:   string(d.EventType),
		Category:    d.Category,
		Label:       d.Label,
		Description: d.Description,
		Featured:    d.Featured,
	}
}

// ToProto converts Webhook into its wire Protobuf message.
func (w Webhook) ToProto() *flowsk_webhook_pb.ProjectWebhook {
	events := make([]string, len(w.Events))
	copy(events, w.Events)
	status := w.LastDeliveryStatus
	if status == "" {
		status = "idle"
	}
	out := &flowsk_webhook_pb.ProjectWebhook{
		Id:                 w.ID.String(),
		WorkspaceId:        w.WorkspaceID.String(),
		ProjectId:          w.ProjectID.String(),
		Name:               w.Name,
		TargetUrl:          w.TargetURL,
		Events:             events,
		Enabled:            w.Enabled,
		LastDeliveryStatus: status,
		LastHttpStatus:     w.LastHTTPStatus,
		LastError:          w.LastError,
	}
	if w.LastDeliveredAt != nil && !w.LastDeliveredAt.IsZero() {
		out.LastDeliveredAt = timestamppb.New(w.LastDeliveredAt.UTC())
	}
	if !w.CreatedAt.IsZero() {
		out.CreatedAt = timestamppb.New(w.CreatedAt.UTC())
	}
	if !w.UpdatedAt.IsZero() {
		out.UpdatedAt = timestamppb.New(w.UpdatedAt.UTC())
	}
	return out
}

// ToProto converts Delivery into its wire Protobuf message.
func (d Delivery) ToProto() *flowsk_webhook_pb.WebhookDelivery {
	out := &flowsk_webhook_pb.WebhookDelivery{
		Id:              d.ID.String(),
		WorkspaceId:     d.WorkspaceID.String(),
		ProjectId:       d.ProjectID.String(),
		WebhookId:       d.WebhookID.String(),
		EventType:       d.EventType,
		ResourceType:    d.ResourceType,
		ResourceId:      d.ResourceID,
		TargetUrl:       d.TargetURL,
		PayloadJson:     d.PayloadJSON,
		Status:          deliveryStatusToProto(d.Status),
		AttemptCount:    d.AttemptCount,
		MaxAttempts:     d.MaxAttempts,
		HttpStatus:      d.HTTPStatus,
		ResponseExcerpt: d.ResponseExcerpt,
		ErrorMessage:    d.ErrorMessage,
		DurationMs:      d.DurationMS,
	}
	if !d.NextAttemptAt.IsZero() {
		out.NextAttemptAt = timestamppb.New(d.NextAttemptAt.UTC())
	}
	if !d.CreatedAt.IsZero() {
		out.CreatedAt = timestamppb.New(d.CreatedAt.UTC())
	}
	if !d.UpdatedAt.IsZero() {
		out.UpdatedAt = timestamppb.New(d.UpdatedAt.UTC())
	}
	if d.DeliveredAt != nil && !d.DeliveredAt.IsZero() {
		out.DeliveredAt = timestamppb.New(d.DeliveredAt.UTC())
	}
	return out
}

func deliveryStatusToProto(s DeliveryStatus) flowsk_webhook_pb.WebhookDeliveryStatus {
	switch s {
	case DeliveryStatusPending:
		return flowsk_webhook_pb.WebhookDeliveryStatus_WEBHOOK_DELIVERY_STATUS_PENDING
	case DeliveryStatusDelivering:
		return flowsk_webhook_pb.WebhookDeliveryStatus_WEBHOOK_DELIVERY_STATUS_DELIVERING
	case DeliveryStatusSucceeded:
		return flowsk_webhook_pb.WebhookDeliveryStatus_WEBHOOK_DELIVERY_STATUS_SUCCEEDED
	case DeliveryStatusFailed:
		return flowsk_webhook_pb.WebhookDeliveryStatus_WEBHOOK_DELIVERY_STATUS_FAILED
	default:
		return flowsk_webhook_pb.WebhookDeliveryStatus_WEBHOOK_DELIVERY_STATUS_UNSPECIFIED
	}
}
