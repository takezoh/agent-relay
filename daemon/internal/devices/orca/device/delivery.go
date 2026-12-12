package device

import (
	"context"
	"errors"

	"github.com/takezoh/agent-relay/daemon/internal/devices/orca"
)

// ErrNoDeliveryPort is a device without a way to send.
var ErrNoDeliveryPort = errors.New("relay: no delivery port configured")

// Delivery is one message for one bot, as the relay knows it.
type Delivery struct {
	IdempotencyKey string
	BotID          string
	Subject        string
	Body           string
	Chat           string
}

// Receipt is the sending side's id for a delivered message and the chat it
// landed in, when the sending side said so.
type Receipt struct {
	Ref    string
	ChatID string
}

// DeliveryPort sends one message to one bot.
type DeliveryPort interface {
	Deliver(ctx context.Context, d Delivery) (Receipt, error)
}

// OrcaPort is the Orca CLI surface the device needs.
type OrcaPort interface {
	// BotList is `orca bot list --json`.
	BotList(ctx context.Context) ([]orca.Bot, error)
	// SendDetailed is `orca orchestration send` plus the outcome classification.
	SendDetailed(ctx context.Context, req orca.SendRequest) (orca.SendResult, error)
}

// OrcaDelivery is the DeliveryPort the daemon uses: one Delivery becomes one
// `orca orchestration send`, keyed by the delivery's idempotency key
// (`--retry-request`), and Orca's messageId comes back as the receipt.
//
// It is deliberately thin. The Orca-specific work (environment sanitising, the
// sender handle, `--on` resolution, the request id, refusal classification)
// belongs to devices/orca.
type OrcaDelivery struct {
	Orca OrcaPort
}

// Deliver implements DeliveryPort.
func (d OrcaDelivery) Deliver(ctx context.Context, in Delivery) (Receipt, error) {
	if d.Orca == nil {
		return Receipt{}, ErrNoDeliveryPort
	}
	result, err := d.Orca.SendDetailed(ctx, orca.SendRequest{
		BotUUID:        in.BotID,
		Subject:        in.Subject,
		Body:           in.Body,
		IdempotencyKey: in.IdempotencyKey,
		Chat:           in.Chat,
	})
	if err != nil {
		return Receipt{}, err
	}
	return Receipt{Ref: result.MessageID, ChatID: result.ChatID}, nil
}
