package relay

import (
	"context"
	"errors"

	"github.com/takezoh/agent-relay/adapters/orca"
	"github.com/takezoh/agent-relay/daemon/internal/dispatch"
)

// ErrNoDeliveryPort is a loop without a way to send.
var ErrNoDeliveryPort = errors.New("relay: no delivery port configured")

// OrcaDelivery is the DeliveryPort the daemon uses: it turns one Delivery into
// one `orca orchestration send` and hands back Orca's messageId.
//
// It is deliberately thin. The Orca-specific work (environment sanitising, the
// sender handle, `--on` resolution, refusal classification and its single
// bounded retries) belongs to adapters/orca.OrcaCliAdapter, which is what Orca
// points at.
type OrcaDelivery struct {
	Orca OrcaPort
}

// Deliver implements DeliveryPort.
func (d OrcaDelivery) Deliver(ctx context.Context, in Delivery) (Receipt, error) {
	if d.Orca == nil {
		return Receipt{}, ErrNoDeliveryPort
	}
	result, err := d.Orca.SendDetailed(ctx, orca.SendRequest{
		BotUUID: in.BotID,
		Subject: in.Subject,
		Body:    in.Body,
	})
	if err != nil {
		var sendErr *orca.SendError
		failure := &dispatch.SendFailure{Uncertain: orca.OutcomeOf(err) == orca.OutcomeUnknown, Cause: err}
		if errors.As(err, &sendErr) {
			failure.Code = sendErr.Code
		}
		return Receipt{}, failure
	}
	return Receipt{Ref: result.MessageID}, nil
}
