// Package audit is the contract of the audit trail, between the services
// recording events and the audit listener archiving them: the format of the
// messages and the queues they go through.
//
// Services record events with auditlog, the listener is auditlistener. This
// package knows neither, nor any database or storage.
package audit

import (
	"time"

	"github.com/google/uuid"

	"api/internal/platform/messaging"
)

// Topic is the outbox topic (routing key) of audit events.
const Topic = "audit.event"

// Queue holds the events of every service, waiting for the audit listener.
const Queue = "audit.events"

// DeliveredTopic is the topic (routing key) of the delivery confirmations of
// a service.
func DeliveredTopic(service string) string { return Queue + ".delivered." + service }

// DeliveredQueue holds the confirmations waiting for a service. Each service
// has its own: it only hears about its own events.
func DeliveredQueue(service string) string { return Queue + ".delivered." + service }

// ListenerQueues returns the queues the audit listener declares. It does not
// know the services: each one declares its own confirmation queue.
func ListenerQueues() []messaging.Queue {
	return []messaging.Queue{{Name: Queue, Bindings: []string{Topic}}}
}

// ServiceQueues returns the queues a service recording events declares,
// including the one of the listener: its events wait there while no listener
// has ever run.
func ServiceQueues(service string) []messaging.Queue {
	return append(ListenerQueues(),
		messaging.Queue{Name: DeliveredQueue(service), Bindings: []string{DeliveredTopic(service)}})
}

// Version is the format of the events written today. Archived events can
// never be converted: raise it on any change a reader has to know about, so
// that the older ones stay readable.
const Version = 1

// Event is one audited fact.
type Event struct {
	// Type is <domain>.<fact>, e.g. auth.login.
	Type       string    `json:"type"`
	OccurredAt time.Time `json:"occurred_at"`
	// ActorID identifies who acted (subject of the identity provider).
	ActorID string `json:"actor_id,omitempty"`
	// IP is the client address, kept for connection logs (LCEN).
	IP string `json:"ip,omitempty"`
	// RequestID correlates the event with the logs of the request.
	RequestID string `json:"request_id,omitempty"`
	// UserAgent describes the browser and device, as sent by the client.
	// Recorded for logins only, to spot an unusual access.
	UserAgent string `json:"user_agent,omitempty"`
	// Data holds the facts specific to the event type: identifiers,
	// amounts, statuses. Never secrets.
	Data map[string]string `json:"data,omitempty"`
}

// Message is an event on its way to the audit trail. Its identifier is the
// one of the broker message, and is added to the archived object.
type Message struct {
	Version int `json:"version"`
	// Service recorded the event, and is told once it is archived.
	Service string `json:"service"`
	Event
}

// Delivered confirms that an event is in the audit trail.
type Delivered struct {
	// ID is the outbox identifier of the event.
	ID uuid.UUID `json:"id"`
}
