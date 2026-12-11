package host

import (
	"context"
	"errors"

	"github.com/takezoh/agent-relay/daemon/internal/devices/orca"
)

// ErrNoDeliveryPort is a loop without a way to send.
var ErrNoDeliveryPort = errors.New("relay: no delivery port configured")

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
