package outboxrelay_test

import (
	"testing"

	"github.com/stretchr/testify/require"

	eventsv1 "github.com/dticket/backend/gen/dticket/events/v1"
	"github.com/dticket/backend/internal/platform/outboxrelay"
)

func TestRoutesOfSagaEvents(t *testing.T) {
	reply := string((&eventsv1.FulfilmentReply{}).ProtoReflect().Descriptor().FullName())
	cmd := string((&eventsv1.FulfilmentCommand{}).ProtoReflect().Descriptor().FullName())
	require.Equal(t, "dticket.commerce.fulfilment.v1", outboxrelay.TopicFulfilment)
	require.Equal(t, "dticket.notification.email.v1", outboxrelay.TopicEmail)
	cases := []struct {
		routes map[string]string
		typ    string
		topic  string
		schema string
	}{
		{outboxrelay.TicketingRoutes, "fulfilment.completed", outboxrelay.TopicFulfilment, reply},
		{outboxrelay.TicketingRoutes, "fulfilment.failed", outboxrelay.TopicFulfilment, reply},
		{outboxrelay.TicketingRoutes, "fulfilment.reverted", outboxrelay.TopicFulfilment, reply},
		{outboxrelay.TicketingRoutes, "fulfilment.revert_refused", outboxrelay.TopicFulfilment, reply},
		{outboxrelay.CommerceRoutes, "fulfilment.requested", outboxrelay.TopicOrder, cmd},
		{outboxrelay.CommerceRoutes, "fulfilment.revert_requested", outboxrelay.TopicOrder, cmd},
		{outboxrelay.NotificationRoutes, "email.sent", outboxrelay.TopicEmail, ""},
		{outboxrelay.NotificationRoutes, "email.failed", outboxrelay.TopicEmail, ""},
	}
	for _, c := range cases {
		require.Equal(t, c.topic, c.routes[c.typ], c.typ)
		s, ok := outboxrelay.Schemas[c.typ]
		require.True(t, ok, c.typ)
		if c.schema != "" {
			require.Equal(t, c.schema, s, c.typ)
		}
	}
	// no type is routed by two services to different topics
	seen := map[string]string{}
	for _, routes := range []map[string]string{outboxrelay.WaitingRoomRoutes, outboxrelay.TicketingRoutes, outboxrelay.IdentityRoutes,
		outboxrelay.CommerceRoutes, outboxrelay.CatalogRoutes, outboxrelay.NotificationRoutes} {
		for typ, topic := range routes {
			if prev, ok := seen[typ]; ok {
				require.Equal(t, prev, topic, typ)
			}
			seen[typ] = topic
		}
	}
}
