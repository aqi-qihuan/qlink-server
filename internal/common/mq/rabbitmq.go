package mq

import (
	"context"
	"encoding/json"
	"fmt"
	"log"
	"sync/atomic"
	"time"

	amqp "github.com/rabbitmq/amqp091-go"
)

// RabbitMQ wraps the AMQP connection and provides publish/consume helpers.
type RabbitMQ struct {
	conn    *amqp.Connection
	channel *amqp.Channel
	// fatalCh reports a lost connection that cannot be recovered in-process.
	// Owners must watch it and exit non-zero so the supervisor restarts the
	// process (which re-declares exchanges/queues/bindings from scratch).
	fatalCh chan error
	// closing is set by Close() so an intentional shutdown is not reported as
	// a fatal connection loss (which would kill the process during stop).
	closing atomic.Bool
}

// NewRabbitMQ connects to RabbitMQ and returns a wrapper.
func NewRabbitMQ(url string) (*RabbitMQ, error) {
	conn, err := amqp.Dial(url)
	if err != nil {
		return nil, fmt.Errorf("rabbitmq dial failed: %w", err)
	}
	ch, err := conn.Channel()
	if err != nil {
		conn.Close()
		return nil, fmt.Errorf("rabbitmq channel failed: %w", err)
	}
	r := &RabbitMQ{conn: conn, channel: ch, fatalCh: make(chan error, 1)}
	r.monitorConnection()
	return r, nil
}

// Fatal returns a channel that emits once when the AMQP connection is lost.
// A nil channel means the wrapper has no live connection to monitor.
func (r *RabbitMQ) Fatal() <-chan error {
	if r == nil {
		return nil
	}
	return r.fatalCh
}

// monitorConnection watches both connection and channel close events.
// The event is delivered non-blockingly so a slow/absent listener never
// blocks the AMQP library's notification goroutine.
func (r *RabbitMQ) monitorConnection() {
	connClose := r.conn.NotifyClose(make(chan *amqp.Error, 1))
	chClose := r.channel.NotifyClose(make(chan *amqp.Error, 1))
	go func() {
		select {
		case err, ok := <-connClose:
			if ok {
				r.signalFatal(fmt.Errorf("rabbitmq connection closed: %w", err))
			}
		case err, ok := <-chClose:
			if ok {
				r.signalFatal(fmt.Errorf("rabbitmq channel closed: %w", err))
			}
		}
	}()
}

// signalFatal delivers the first fatal event; later events are dropped.
// Intentional shutdowns never produce a fatal signal.
func (r *RabbitMQ) signalFatal(err error) {
	if err == nil || r.closing.Load() {
		return
	}
	select {
	case r.fatalCh <- err:
	default:
	}
}

// Channel returns the underlying AMQP channel.
func (r *RabbitMQ) Channel() *amqp.Channel {
	return r.channel
}

// DeclareExchange declares a topic exchange.
func (r *RabbitMQ) DeclareExchange(name string) error {
	return r.channel.ExchangeDeclare(name, "topic", true, false, false, false, nil)
}

// DeclareQueue declares a durable queue.
func (r *RabbitMQ) DeclareQueue(name string, args amqp.Table) (amqp.Queue, error) {
	return r.channel.QueueDeclare(name, true, false, false, false, args)
}

// BindQueue binds a queue to an exchange with a routing key.
func (r *RabbitMQ) BindQueue(queueName, routingKey, exchangeName string) error {
	return r.channel.QueueBind(queueName, routingKey, exchangeName, false, nil)
}

// PublishJSON publishes a JSON-serializable message to an exchange.
func (r *RabbitMQ) PublishJSON(exchange, routingKey string, body any) error {
	data, err := json.Marshal(body)
	if err != nil {
		return fmt.Errorf("json marshal failed: %w", err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	return r.channel.PublishWithContext(ctx, exchange, routingKey, false, false, amqp.Publishing{
		ContentType:  "application/json",
		DeliveryMode: amqp.Persistent,
		Timestamp:    time.Now(),
		Body:         data,
	})
}

// Consume starts consuming from a queue with panic recovery and retry limits.
// Handler panics are recovered to prevent goroutine crashes.
// Failed messages are requeued until they exceed the max retry duration (5min),
// then dropped to prevent infinite requeue loops.
// On connection loss, Fatal() fires — the owner must exit non-zero so the
// supervisor restarts the process. This consumer goroutine exits when the
// channel closes; it never silently stops the service while staying "healthy".
func (r *RabbitMQ) Consume(queueName, consumerTag string, handler func([]byte) error) error {
	msgs, err := r.channel.Consume(queueName, consumerTag, false, false, false, false, nil)
	if err != nil {
		return fmt.Errorf("consume failed: %w", err)
	}

	go func() {
		for msg := range msgs {
			r.handleMessage(msg, queueName, handler)
		}
		log.Printf("[RabbitMQ] consumer %s stopped (channel closed)", queueName)
		// If the channel closed unexpectedly, ensure a fatal signal exists even
		// if monitorConnection missed it. Close() sets closing first, so an
		// intentional shutdown never reaches this path.
		r.signalFatal(fmt.Errorf("rabbitmq consumer %s stopped", queueName))
	}()
	return nil
}

// handleMessage processes a single message with panic recovery and retry limits.
func (r *RabbitMQ) handleMessage(msg amqp.Delivery, queueName string, handler func([]byte) error) {
	defer func() {
		if rec := recover(); rec != nil {
			log.Printf("[RabbitMQ] handler panic on %s: %v", queueName, rec)
			msg.Nack(false, false) // drop poison message
		}
	}()

	if err := handler(msg.Body); err != nil {
		// Limit retry duration: if the message is older than 5 minutes, drop it
		// to prevent infinite requeue loops. Without a DLX, this is the simplest
		// way to avoid poison messages consuming CPU and log space forever.
		if !msg.Timestamp.IsZero() && time.Since(msg.Timestamp) > 5*time.Minute {
			log.Printf("[RabbitMQ] message on %s older than 5min, dropping: %v", queueName, err)
			msg.Nack(false, false)
		} else {
			log.Printf("[RabbitMQ] consume error on %s: %v", queueName, err)
			msg.Nack(false, true) // requeue for retry
		}
	} else {
		msg.Ack(false)
	}
}

// Close closes the channel and connection. It marks the wrapper as closing
// first so the fatal watcher does not kill the process during a graceful stop.
func (r *RabbitMQ) Close() {
	r.closing.Store(true)
	if r.channel != nil {
		r.channel.Close()
	}
	if r.conn != nil {
		r.conn.Close()
	}
}

// FailOnFatal exits the process with a non-zero status if the RabbitMQ
// connection is lost. Services using long-lived consumers must call this in a
// goroutine; the supervisor (systemd Restart=on-failure) then restarts them
// with a fresh connection and re-declared topology.
// It never returns for a healthy connection, so call as: go rmq.FailOnFatal().
func (r *RabbitMQ) FailOnFatal() {
	if r == nil {
		return
	}
	if err, ok := <-r.Fatal(); ok {
		log.Fatalf("[RabbitMQ] fatal connection error, exiting for supervisor restart: %v", err)
	}
}
