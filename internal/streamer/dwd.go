package streamer

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"net/url"
	"strings"
	"time"

	"github.com/redis/go-redis/v9"
	"github.com/segmentio/kafka-go"

	"github.com/aqi/qlink-server/internal/common/constant"
	"github.com/aqi/qlink-server/internal/common/util"
)

// decodeJSONUseNumber preserves large integer IDs (e.g. 18-digit accountNo)
// as json.Number instead of float64, which would lose precision.
func decodeJSONUseNumber(raw []byte, dst any) error {
	dec := json.NewDecoder(strings.NewReader(string(raw)))
	dec.UseNumber()
	return dec.Decode(dst)
}

const (
	odsTopic   = "ods_link_visit_topic"
	dwdTopic   = "dwd_link_visit_topic"
	dwdGroupID = "dwd_short_link_group"
)

// errVisitorState marks a transient visitor-state failure (Redis down).
// Such messages must not be offset-committed; malformed events are skipped.
var errVisitorState = errors.New("visitor state unavailable")

// DWDJob reads from ODS, enriches events, writes to DWD.
type DWDJob struct {
	reader *kafka.Reader
	writer *kafka.Writer
	rdb    *redis.Client
	cancel context.CancelFunc
}

func NewDWDJob(brokers string, rdb *redis.Client) *DWDJob {
	reader := kafka.NewReader(kafka.ReaderConfig{
		Brokers:     strings.Split(brokers, ","),
		Topic:       odsTopic,
		GroupID:     dwdGroupID,
		StartOffset: kafka.LastOffset,
		MaxBytes:    10e6,
	})
	writer := &kafka.Writer{
		Addr:         kafka.TCP(strings.Split(brokers, ",")...),
		Topic:        dwdTopic,
		Balancer:     &kafka.LeastBytes{},
		BatchTimeout: 100 * time.Millisecond,
		RequiredAcks: kafka.RequireOne,
	}
	return &DWDJob{reader: reader, writer: writer, rdb: rdb}
}

func (j *DWDJob) Run(ctx context.Context) {
	ctx, cancel := context.WithCancel(ctx)
	j.cancel = cancel
	log.Println("[DWD] Started: consuming from", odsTopic)

	for {
		msg, err := j.reader.FetchMessage(ctx)
		if err != nil {
			if ctx.Err() != nil {
				log.Println("[DWD] Stopped")
				return
			}
			log.Printf("[DWD] fetch error: %v", err)
			time.Sleep(time.Second)
			continue
		}

		result, err := j.process(ctx, msg.Value)
		if err != nil {
			if errors.Is(err, errVisitorState) {
				// Redis/state failure: leave the offset uncommitted so Kafka
				// redelivers instead of recording a wrong is_new value.
				log.Printf("[DWD] transient process error: %v (offset not committed)", err)
				time.Sleep(time.Second)
				continue
			}
			// Permanent errors (e.g. malformed JSON) must not block the partition.
			log.Printf("[DWD] skip invalid message: %v", err)
			j.reader.CommitMessages(ctx, msg)
			continue
		}

		err = j.writer.WriteMessages(ctx, kafka.Message{Value: []byte(result)})
		if err != nil {
			log.Printf("[DWD] write error: %v", err)
			// Do NOT commit on write failure — let the message be re-delivered
			// so visit logs are not permanently lost. Previously, committing
			// here caused data loss whenever Kafka writes failed.
			time.Sleep(time.Second)
			continue
		}

		j.reader.CommitMessages(ctx, msg)
	}
}

func (j *DWDJob) Stop() {
	if j.cancel != nil {
		j.cancel()
	}
	j.reader.Close()
	j.writer.Close()
}

func (j *DWDJob) process(ctx context.Context, raw []byte) (string, error) {
	var obj map[string]any
	if err := decodeJSONUseNumber(raw, &obj); err != nil {
		return "", fmt.Errorf("json parse: %w", err)
	}

	// Generate device unique ID
	udid := generateDeviceID(obj)
	obj["udid"] = udid

	// Extract referer host
	referer := extractReferer(obj)
	obj["referer"] = referer

	// New/old visitor detection via Redis. A state failure must surface so
	// the caller leaves the Kafka offset uncommitted for redelivery.
	isNew, err := j.checkNewVisitor(ctx, udid, obj)
	if err != nil {
		return "", err
	}
	obj["is_new"] = isNew

	result, _ := json.Marshal(obj)
	return string(result), nil
}

// generateDeviceID computes MD5 of TreeMap(ip, event, bizId, userAgent).toString()
// Compatible with Java's DeviceUtil.geneWebUniqueDeviceId(TreeMap).
func generateDeviceID(obj map[string]any) string {
	ip, _ := obj["ip"].(string)
	event, _ := obj["event"].(string)
	bizID, _ := obj["bizId"].(string)

	var userAgent string
	if data, ok := obj["data"].(map[string]any); ok {
		userAgent, _ = data["user-agent"].(string)
	}

	// Java TreeMap.toString() format with keys sorted alphabetically:
	// {bizId=xxx, event=xxx, ip=xxx, userAgent=xxx}
	input := fmt.Sprintf("{bizId=%s, event=%s, ip=%s, userAgent=%s}", bizID, event, ip, userAgent)
	return util.MD5(input)
}

// extractReferer extracts the host from the referer URL in the event data.
func extractReferer(obj map[string]any) string {
	data, ok := obj["data"].(map[string]any)
	if !ok {
		return ""
	}
	referer, _ := data["referer"].(string)
	if referer == "" {
		return ""
	}
	u, err := url.Parse(referer)
	if err != nil {
		return ""
	}
	return u.Host
}

// checkNewVisitor determines if the visitor is new (1) or returning (0).
// Uses Redis to track the last visit date per device ID. Any Redis failure
// returns errVisitorState so the caller can redeliver; fail-open here used
// to mark every visitor as new during an outage and inflate PV/UV reports.
func (j *DWDJob) checkNewVisitor(ctx context.Context, udid string, obj map[string]any) (int, error) {
	if udid == "" {
		return 1, nil
	}

	ts := parseInt64Value(obj["ts"])
	if ts <= 0 {
		ts = time.Now().UnixMilli()
	}
	currentDate := FormatDate(ts)
	redisKey := constant.RedisKey("streamer:visitor:" + udid)

	visitorTTL := 30 * 24 * time.Hour // 30 days TTL to prevent Redis unbounded growth

	stored, err := j.rdb.Get(ctx, redisKey).Result()
	switch {
	case err == redis.Nil:
		if err := j.rdb.Set(ctx, redisKey, currentDate, visitorTTL).Err(); err != nil {
			return 0, fmt.Errorf("%w: set first visit: %v", errVisitorState, err)
		}
		return 1, nil
	case err != nil:
		return 0, fmt.Errorf("%w: get visitor: %v", errVisitorState, err)
	}

	if strings.EqualFold(stored, currentDate) {
		return 0, nil // returning visitor
	}

	// Different day => new visitor, update state
	if err := j.rdb.Set(ctx, redisKey, currentDate, visitorTTL).Err(); err != nil {
		return 0, fmt.Errorf("%w: set visitor: %v", errVisitorState, err)
	}
	return 1, nil
}
