package outboxrelay

import (
	"google.golang.org/protobuf/proto"

	eventsv1 "github.com/dticket/backend/gen/dticket/events/v1"
)

// Topics of the plan's topic table that the outbox feeds.
const (
	TopicOrder        = "dticket.commerce.order.v1"
	TopicPayment      = "dticket.commerce.payment.v1"
	TopicCatalogEvent = "dticket.catalog.event.v1"
	TopicEventState   = "dticket.catalog.event-state.v1"
	TopicTicket       = "dticket.ticketing.ticket.v1"
	TopicFulfilment   = "dticket.commerce.fulfilment.v1"
	TopicEmail        = "dticket.notification.email.v1"
	TopicCustomer     = "dticket.identity.customer-state.v1"
	TopicSessionState = "dticket.waitingroom.session-state.v1"
	TopicRevocation   = "dticket.waitingroom.revocation.v1"
)

// WaitingRoomRoutes routes the outbox of the waitingroom schema (cmd/queue's controller; rows written by the
// session / revocation / admission triggers of migrations/waitingroom/00003).
var WaitingRoomRoutes = map[string]string{
	"waitingroom.session.state":     TopicSessionState,
	"waitingroom.admission.revoked": TopicRevocation,
	"waitingroom.customer.revoked":  TopicRevocation,
}

// TicketingRoutes routes the outbox of the ticketing schema (the ticketing service).
var TicketingRoutes = map[string]string{
	"tickets.issued":             TopicTicket,
	"ticket.voided":              TopicTicket,
	"ticket.checked_in":          TopicTicket,
	"checkin.duplicate_detected": TopicTicket,

	// the replies of the order saga's FULFIL / REVERT_FULFILMENT steps (commerce reads them in group commerce.saga-replies)
	"fulfilment.completed":      TopicFulfilment,
	"fulfilment.failed":         TopicFulfilment,
	"fulfilment.reverted":       TopicFulfilment,
	"fulfilment.revert_refused": TopicFulfilment,
}

// NotificationRoutes routes the outbox of the notification schema (the notification service's relay; not wired
// until the saga's NOTIFY step writes email.* rows).
var NotificationRoutes = map[string]string{
	"email.sent":   TopicEmail,
	"email.failed": TopicEmail,
}

// IdentityRoutes routes the outbox of the identity schema (cmd/identity).
var IdentityRoutes = map[string]string{
	"identity.customer.state": TopicCustomer,
}

// CommerceRoutes routes the outbox of the commerce schema (cmd/commerce). "" = dropped: marked published with
// topic NULL, never sent (hold / sold bookkeeping). A type missing here is not published and stays pending
// (and counted in dticket_outbox_pending), so a new event type cannot be lost by forgetting its route.
var CommerceRoutes = map[string]string{
	"order.created":               TopicOrder,
	"order.paid":                  TopicOrder,
	"order.cancelled":             TopicOrder,
	"order.expired":               TopicOrder,
	"order.late_payment_refunded": TopicOrder,
	"order.refunded":              TopicOrder,
	"order.partially_refunded":    TopicOrder,

	// the saga's commands to ticketing (retry of a failed FULFIL, revert of issued tickets); the order topic's
	// consumers skip types they do not handle
	"fulfilment.requested":        TopicOrder,
	"fulfilment.revert_requested": TopicOrder,

	"refund.approved":         TopicPayment,
	"refund.completed":        TopicPayment,
	"refund.failed":           TopicPayment,
	"payment.attempt_failed":  TopicPayment,
	"payment.incident_opened": TopicPayment,

	"inventory.hold.created":    "",
	"inventory.hold.released":   "",
	"inventory.hold.converted":  "",
	"inventory.sold.reacquired": "",
	"inventory.sold.released":   "",
}

// CatalogRoutes routes the outbox of the catalog schema (cmd/catalog); catalog.show.rescheduled is dropped
// (the topic table does not carry it): a show's new start reaches the services in catalog.event.state, written
// in the same transaction (ticketing: group ticketing.show-schedule → ticketing.show_schedule).
var CatalogRoutes = map[string]string{
	"catalog.event.cancelled":    TopicCatalogEvent,
	"catalog.show.cancelled":     TopicCatalogEvent,
	"catalog.event.sale_stopped": TopicCatalogEvent,
	"catalog.event.sale_resumed": TopicCatalogEvent,
	"catalog.show.rescheduled":   "",
	"catalog.event.state":        TopicEventState,
}

// Schemas maps an event type to the proto message of its payload (the dt-schema header).
var Schemas = func() map[string]string {
	name := func(m proto.Message) string { return string(m.ProtoReflect().Descriptor().FullName()) }
	return map[string]string{
		"order.created":                 name(&eventsv1.OrderCreated{}),
		"order.paid":                    name(&eventsv1.OrderPaid{}),
		"order.cancelled":               name(&eventsv1.OrderCancelled{}),
		"order.expired":                 name(&eventsv1.OrderExpired{}),
		"order.late_payment_refunded":   name(&eventsv1.OrderRefunded{}),
		"order.refunded":                name(&eventsv1.OrderRefunded{}),
		"order.partially_refunded":      name(&eventsv1.OrderRefunded{}),
		"refund.approved":               name(&eventsv1.RefundEvent{}),
		"refund.completed":              name(&eventsv1.RefundEvent{}),
		"refund.failed":                 name(&eventsv1.RefundEvent{}),
		"payment.attempt_failed":        name(&eventsv1.PaymentEvent{}),
		"payment.incident_opened":       name(&eventsv1.PaymentEvent{}),
		"catalog.event.cancelled":       name(&eventsv1.CatalogFact{}),
		"catalog.show.cancelled":        name(&eventsv1.CatalogFact{}),
		"catalog.event.sale_stopped":    name(&eventsv1.CatalogFact{}),
		"catalog.event.sale_resumed":    name(&eventsv1.CatalogFact{}),
		"catalog.event.state":           name(&eventsv1.EventState{}),
		"identity.customer.state":       name(&eventsv1.CustomerState{}),
		"tickets.issued":                name(&eventsv1.TicketsIssued{}),
		"ticket.voided":                 name(&eventsv1.TicketVoided{}),
		"ticket.checked_in":             name(&eventsv1.TicketCheckedIn{}),
		"checkin.duplicate_detected":    name(&eventsv1.CheckinDuplicateDetected{}),
		"fulfilment.completed":          name(&eventsv1.FulfilmentReply{}),
		"fulfilment.failed":             name(&eventsv1.FulfilmentReply{}),
		"fulfilment.reverted":           name(&eventsv1.FulfilmentReply{}),
		"fulfilment.revert_refused":     name(&eventsv1.FulfilmentReply{}),
		"fulfilment.requested":          name(&eventsv1.FulfilmentCommand{}),
		"fulfilment.revert_requested":   name(&eventsv1.FulfilmentCommand{}),
		"email.sent":                    name(&eventsv1.EmailEvent{}),
		"email.failed":                  name(&eventsv1.EmailEvent{}),
		"waitingroom.session.state":     name(&eventsv1.SessionState{}),
		"waitingroom.admission.revoked": name(&eventsv1.Revocation{}),
		"waitingroom.customer.revoked":  name(&eventsv1.Revocation{}),
		"inventory.availability":        name(&eventsv1.Availability{}),
	}
}()
