package streamer

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"strings"
	"time"

	"github.com/redis/go-redis/v9"
	"github.com/segmentio/kafka-go"

	"github.com/aqi/qlink-server/internal/common/constant"
)

const (
	dwmUVSourceTopic = "dwm_link_visit_topic"
	dwmUVSinkTopic   = "dwm_unique_visitor_topic"
	dwmUVGroupID     = "dwm_unique_visitor_group"
	uvTTL            = 24 * time.Hour
)

// DWMUVJob reads from DWM-Wide, filters to unique visitors only, writes to DWM-UV.
type DWMUVJob struct {
	reader *kafka.Reader
	writer *kafka.Writer
	rdb    *redis.Client
	cancel context.CancelFunc
}

func NewDWMUVJob(brokers string, rdb *redis.Client) *DWMUVJob {
	reader := kafka.NewReader(kafka.ReaderConfig{
		Brokers:     strings.Split(brokers, ","),
		Topic:       dwmUVSourceTopic,
		GroupID:     dwmUVGroupID,
		StartOffset: kafka.LastOffset,
		MaxBytes:    10e6,
	})
	writer := &kafka.Writer{
		Addr:         kafka.TCP(strings.Split(brokers, ",")...),
		Topic:        dwmUVSinkTopic,
		Balancer:     &kafka.LeastBytes{},
		BatchTimeout: 100 * time.Millisecond,
		RequiredAcks: kafka.RequireOne,
	}
	return &DWMUVJob{reader: reader, writer: writer, rdb: rdb}
}

func (j *DWMUVJob) Run(ctx context.Context) {
	ctx, cancel := context.WithCancel(ctx)
	j.cancel = cancel
	log.Println("[DWM-UV] Started: consuming from", dwmUVSourceTopic)

	for {
		msg, err := j.reader.FetchMessage(ctx)
		if err != nil {
			if ctx.Err() != nil {
				log.Println("[DWM-UV] Stopped")
				return
			}
			log.Printf("[DWM-UV] fetch error: %v", err)
			time.Sleep(time.Second)
			continue
		}

		isUnique, currentDate, udid, err := j.checkUniqueVisitorRead(ctx, msg.Value)
		if err != nil {
			if errors.Is(err, errVisitorState) {
				log.Printf("[DWM-UV] transient state error: %v", err)
				time.Sleep(time.Second)
				continue
			}
			// Permanent parse error: commit so one poison message cannot block the partition.
			log.Printf("[DWM-UV] skip invalid message: %v", err)
			j.reader.CommitMessages(ctx, msg)
			continue
		}

		if isUnique {
			err = j.writer.WriteMessages(ctx, kafka.Message{Value: msg.Value})
			if err != nil {
				log.Printf("[DWM-UV] write error: %v", err)
				// Do NOT commit on write failure — re-deliver.
				time.Sleep(time.Second)
				continue
			}
			if err := j.markUniqueVisitor(ctx, udid, currentDate); err != nil {
				log.Printf("[DWM-UV] mark visitor state error: %v", err)
				time.Sleep(time.Second)
				continue
			}
		}

		j.reader.CommitMessages(ctx, msg)
	}
}

func (j *DWMUVJob) Stop() {
	if j.cancel != nil {
		j.cancel()
	}
	j.reader.Close()
	j.writer.Close()
}

// checkUniqueVisitor returns true if this is the first visit for this udid today.
// Uses Redis SETNX with 1-day TTL (matches Java's ValueState + TTL of 1 day).
func (j *DWMUVJob) checkUniqueVisitor(ctx context.Context, raw []byte) (bool, error) {
	isUnique, currentDate, udid, err := j.checkUniqueVisitorRead(ctx, raw)
	if err != nil || !isUnique {
		return isUnique, err
	}
	if err := j.markUniqueVisitor(ctx, udid, currentDate); err != nil {
		return false, err
	}
	return true, nil
}

func (j *DWMUVJob) checkUniqueVisitorRead(ctx context.Context, raw []byte) (bool, string, string, error) {
	var obj map[string]any
	if err := json.Unmarshal(raw, &obj); err != nil {
		return false, "", "", err
	}
	udid, _ := obj["udid"].(string)
	if udid == "" {
		return true, "", "", nil
	}
	visitTime := parseInt64Value(obj["visitTime"])
	if visitTime <= 0 {
		visitTime = time.Now().UnixMilli()
	}
	currentDate := FormatDate(visitTime)
	stored, err := j.rdb.Get(ctx, constant.RedisKey("streamer:uv:"+udid)).Result()
	switch {
	case err == redis.Nil:
		return true, currentDate, udid, nil
	case err != nil:
		return false, "", "", fmt.Errorf("redis GET failed: %w", err)
	}
	return !strings.EqualFold(stored, currentDate), currentDate, udid, nil
}

func (j *DWMUVJob) markUniqueVisitor(ctx context.Context, udid, currentDate string) error {
	if udid == "" {
		return nil
	}
	if err := j.rdb.Set(ctx, constant.RedisKey("streamer:uv:"+udid), currentDate, uvTTL).Err(); err != nil {
		return fmt.Errorf("%w: set uv state: %v", errVisitorState, err)
	}
	return nil
}
