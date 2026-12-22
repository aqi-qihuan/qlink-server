package mq

import (
	"context"
	"encoding/json"
	"fmt"
	"log"
	"strconv"
	"sync"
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
	closing   atomic.Bool
	publishMu sync.Mutex
	confirmCh <-chan amqp.Confirmation
}

const (
	// Retry topology: failed deliveries are published to <queue>.retry with an
	// increasing per-message TTL; the queue dead-letters them back to the
	// original queue via the default exchange. After maxDeliveryRetries the
	// message is moved to <queue>.dlq for inspection instead of being requeued.
	maxDeliveryRetries = 3
	retryHeader        = "x-qlink-retry"
	retryQueueTTLMS    = 60000 // upper bound; per-message expiration is shorter
)

func retryBackoff(attempt int) time.Duration {
	switch attempt {
	case 1:
		return 2 * time.Second
	case 2:
		return 10 * time.Second
	default:
		return 60 * time.Second
	}
}

func deliveryRetryCount(headers amqp.Table) int {
	if headers == nil {
		return 0
	}
	switch v := headers[retryHeader].(type) {
	case int32:
		return int(v)
	case int64:
		return int(v)
	case int:
		return v
	}
	return 0
}

func copyHeaders(headers amqp.Table) amqp.Table {
	out := amqp.Table{}
	for k, v := range headers {
		out[k] = v
	}
	return out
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
	if err := ch.Confirm(false); err != nil {
		conn.Close()
		return nil, fmt.Errorf("rabbitmq publisher confirm failed: %w", err)
	}
	r := &RabbitMQ{
		conn:      conn,
		channel:   ch,
		fatalCh:   make(chan error, 1),
		confirmCh: ch.NotifyPublish(make(chan amqp.Confirmation, 16)),
	}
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
	r.publishMu.Lock()
	defer r.publishMu.Unlock()
	if err := r.channel.PublishWithContext(ctx, exchange, routingKey, true, false, amqp.Publishing{
		ContentType:  "application/json",
		DeliveryMode: amqp.Persistent,
		Timestamp:    time.Now(),
		Body:         data,
	}); err != nil {
		return fmt.Errorf("rabbitmq publish failed: %w", err)
	}
	if r.confirmCh != nil {
		select {
		case confirm, ok := <-r.confirmCh:
			if !ok || !confirm.Ack {
				return fmt.Errorf("rabbitmq publisher nack/closed for %s/%s", exchange, routingKey)
			}
		case <-ctx.Done():
			return fmt.Errorf("rabbitmq publish confirm timeout for %s/%s", exchange, routingKey)
		}
	}
	return nil
}

// Consume starts consuming from a queue with panic recovery and bounded
// retries via a TTL retry queue + DLX; exhausted messages go to a DLQ.
// On connection loss, Fatal() fires — the owner must exit non-zero so the
// supervisor restarts the process. This consumer goroutine exits when the
// channel closes; it never silently stops the service while staying "healthy".
func (r *RabbitMQ) Consume(queueName, consumerTag string, handler func([]byte) error) error {
	if err := r.declareRetryTopology(queueName); err != nil {
		return err
	}
	if err := r.channel.Qos(100, 0, false); err != nil {
		return fmt.Errorf("consume qos failed: %w", err)
	}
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

// declareRetryTopology creates the per-consumer retry/DLQ queues. The retry
// queue dead-letters back to the source queue, giving bounded backoff without
// a tight Nack(requeue=true) loop.
func (r *RabbitMQ) declareRetryTopology(queueName string) error {
	retryArgs := amqp.Table{
		"x-dead-letter-exchange":    "",
		"x-dead-letter-routing-key": queueName,
		"x-message-ttl":             int32(retryQueueTTLMS),
	}
	if _, err := r.channel.QueueDeclare(queueName+".retry", true, false, false, false, retryArgs); err != nil {
		return fmt.Errorf("declare retry queue for %s: %w", queueName, err)
	}
	if _, err := r.channel.QueueDeclare(queueName+".dlq", true, false, false, false, nil); err != nil {
		return fmt.Errorf("declare DLQ for %s: %w", queueName, err)
	}
	return nil
}

// publishRetry re-enqueues a failed delivery with a bounded backoff.
func (r *RabbitMQ) publishRetry(source string, msg amqp.Delivery, headers amqp.Table, attempt int) error {
	return r.channel.PublishWithContext(context.Background(), "", source+".retry", false, false, amqp.Publishing{
		ContentType:  msg.ContentType,
		DeliveryMode: amqp.Persistent,
		Timestamp:    msg.Timestamp,
		Headers:      headers,
		Expiration:   strconv.FormatInt(retryBackoff(attempt).Milliseconds(), 10),
		Body:         msg.Body,
	})
}

// publishDead moves a poison delivery to the dead-letter queue.
func (r *RabbitMQ) publishDead(source string, msg amqp.Delivery, attempt int, cause error) error {
	headers := copyHeaders(msg.Headers)
	headers[retryHeader] = int32(attempt)
	if cause != nil {
		errText := cause.Error()
		if len(errText) > 500 {
			errText = errText[:500]
		}
		headers["x-qlink-error"] = errText
	}
	return r.channel.PublishWithContext(context.Background(), "", source+".dlq", false, false, amqp.Publishing{
		ContentType:  msg.ContentType,
		DeliveryMode: amqp.Persistent,
		Timestamp:    msg.Timestamp,
		Headers:      headers,
		Body:         msg.Body,
	})
}

// handleMessage processes a single message with panic recovery and bounded
// retries: handler errors move to a TTL retry queue, then to a DLQ. No message
// is ever Nack(requeue=true)-looped in a tight loop.
func (r *RabbitMQ) handleMessage(msg amqp.Delivery, queueName string, handler func([]byte) error) {
	defer func() {
		if rec := recover(); rec != nil {
			log.Printf("[RabbitMQ] handler panic on %s: %v", queueName, rec)
			attempt := deliveryRetryCount(msg.Headers) + 1
			if pubErr := r.publishDead(queueName, msg, attempt, fmt.Errorf("panic: %v", rec)); pubErr != nil {
				log.Printf("[RabbitMQ] publish DLQ for panic on %s failed: %v", queueName, pubErr)
				_ = msg.Nack(false, false)
			} else {
				_ = msg.Ack(false)
			}
		}
	}()

	if err := handler(msg.Body); err != nil {
		attempt := deliveryRetryCount(msg.Headers)
		if attempt >= maxDeliveryRetries {
			if pubErr := r.publishDead(queueName, msg, attempt, err); pubErr != nil {
				log.Printf("[RabbitMQ] publish DLQ for %s failed: %v", queueName, pubErr)
			}
			log.Printf("[RabbitMQ] message on %s exhausted %d retries, moved to DLQ: %v", queueName, attempt, err)
			_ = msg.Ack(false)
			return
		}
		next := attempt + 1
		headers := copyHeaders(msg.Headers)
		headers[retryHeader] = int32(next)
		if pubErr := r.publishRetry(queueName, msg, headers, next); pubErr != nil {
			log.Printf("[RabbitMQ] publish retry for %s failed: %v", queueName, pubErr)
			// Rare channel failure: fall back to a single requeue; connection
			// monitor will restart the process if the channel is unusable.
			_ = msg.Nack(false, true)
			return
		}
		log.Printf("[RabbitMQ] message on %s retry %d/%d after %s: %v",
			queueName, next, maxDeliveryRetries, retryBackoff(next), err)
		_ = msg.Ack(false)
		return
	}
	_ = msg.Ack(false)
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
