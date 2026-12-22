package controller

import (
	"context"
	"encoding/xml"
	"io"
	"log"
	"net/http"
	"strings"
	"time"

	"github.com/aqi/qlink-server/internal/common/constant"
	"github.com/aqi/qlink-server/internal/common/enums"
	"github.com/aqi/qlink-server/internal/common/model"
	"github.com/aqi/qlink-server/internal/common/mq"
	"github.com/aqi/qlink-server/internal/common/util"
	"github.com/aqi/qlink-server/internal/shop/component"
	shopdb "github.com/aqi/qlink-server/internal/shop/model"
	"github.com/aqi/qlink-server/internal/shop/service"
	"github.com/gin-gonic/gin"
	"github.com/redis/go-redis/v9"
	"gorm.io/gorm"
)

type CallbackController struct {
	rdb    *redis.Client
	rmq    *mq.RabbitMQ
	payCfg *component.PayConfig
	db     *gorm.DB // for direct order update when MQ unavailable
}

func NewCallbackController(rdb *redis.Client, rmq *mq.RabbitMQ, payCfg *component.PayConfig, db *gorm.DB) *CallbackController {
	return &CallbackController{rdb: rdb, rmq: rmq, payCfg: payCfg, db: db}
}

// WechatCallback handles POST /api/callback/order/v1/wechat.
func (ctrl *CallbackController) WechatCallback(c *gin.Context) {
	log.Printf("[WeChat Callback] received callback")

	// Parse XML body (WeChat Pay V2 uses XML)
	rawBody, err := io.ReadAll(c.Request.Body)
	if err != nil {
		c.JSON(http.StatusOK, gin.H{"code": "FAIL", "message": "read body failed"})
		return
	}

	var notif struct {
		ReturnCode string `xml:"return_code"`
		ResultCode string `xml:"result_code"`
		OutTradeNo string `xml:"out_trade_no"`
		Sign       string `xml:"sign"`
	}
	if err := xml.Unmarshal(rawBody, &notif); err != nil {
		c.JSON(http.StatusOK, gin.H{"code": "FAIL", "message": "parse xml failed"})
		return
	}

	if notif.ReturnCode != "SUCCESS" {
		c.JSON(http.StatusOK, gin.H{"code": "SUCCESS", "message": "忽略"})
		return
	}

	// Signature verification is mandatory: reject when the API key is not
	// configured instead of silently accepting unsigned callbacks.
	if ctrl.payCfg.WechatAPIKey == "" {
		log.Printf("[WeChat Callback] rejected: WechatAPIKey is not configured")
		c.JSON(http.StatusOK, gin.H{"code": "FAIL", "message": "支付未配置"})
		return
	}
	params := xmlToMap(string(rawBody))
	if !component.VerifyWechatV2Sign(params, ctrl.payCfg.WechatAPIKey) {
		log.Printf("[WeChat Callback] signature verification failed")
		c.JSON(http.StatusOK, gin.H{"code": "FAIL", "message": "签名验证失败"})
		return
	}
	log.Printf("[WeChat Callback] signature verified")

	outTradeNo := notif.OutTradeNo
	if outTradeNo != "" {
		ctrl.processOrderCallbackMsg(c.Request.Context(), outTradeNo)
	}

	c.JSON(http.StatusOK, gin.H{"code": "SUCCESS", "message": "成功"})
}

// AlipayCallback handles POST /api/callback/order/v1/alipay.
func (ctrl *CallbackController) AlipayCallback(c *gin.Context) {
	log.Printf("[Alipay Callback] received callback")

	if err := c.Request.ParseForm(); err != nil {
		c.String(http.StatusOK, "fail")
		return
	}

	// Collect all form params
	params := make(map[string]string)
	for k, v := range c.Request.Form {
		if len(v) > 0 {
			params[k] = v[0]
		}
	}

	outTradeNo := params["out_trade_no"]
	tradeStatus := params["trade_status"]

	// Signature verification is mandatory: reject when the public key is not
	// configured instead of silently accepting unsigned callbacks.
	if ctrl.payCfg.AliPublicKey == "" {
		log.Printf("[Alipay Callback] rejected: AliPublicKey is not configured")
		c.String(http.StatusOK, "fail")
		return
	}
	if !component.VerifyAlipaySign(params, ctrl.payCfg.AliPublicKey) {
		log.Printf("[Alipay Callback] signature verification failed for order: %s", outTradeNo)
		c.String(http.StatusOK, "fail")
		return
	}
	log.Printf("[Alipay Callback] signature verified for order: %s", outTradeNo)

	if (tradeStatus == "TRADE_SUCCESS" || tradeStatus == "TRADE_FINISHED") && outTradeNo != "" {
		ctrl.processOrderCallbackMsg(c.Request.Context(), outTradeNo)
	}

	c.String(http.StatusOK, "success")
}

// processOrderCallbackMsg sends a PRODUCT_ORDER_PAY event to MQ.
func (ctrl *CallbackController) processOrderCallbackMsg(ctx context.Context, outTradeNo string) {
	// Idempotency guard via Redis setIfAbsent.
	// TTL=7 days: previously used 0 (never expire), causing unbounded Redis
	// memory growth as every order callback created a permanent key.
	key := constant.RedisKey("pay:callback:" + outTradeNo)
	set, err := ctrl.rdb.SetNX(ctx, key, "1", 7*24*time.Hour).Result()
	if err != nil || !set {
		log.Printf("[Callback] duplicate callback for order: %s", outTradeNo)
		return
	}

	// Look up accountNo from the order (try both sharded tables)
	var accountNo int64
	if ctrl.db != nil {
		for _, tbl := range []string{"product_order_0", "product_order_1"} {
			var order shopdb.ProductOrderDO
			if err := ctrl.db.Table(tbl).Select("account_no").Where("out_trade_no = ?", outTradeNo).First(&order).Error; err == nil {
				accountNo = order.AccountNo
				break
			}
		}
	}

	// Try MQ first
	if ctrl.rmq != nil {
		content, err := service.BuildOrderPayContent(ctrl.db, outTradeNo)
		if err != nil {
			log.Printf("[Callback] build PRODUCT_ORDER_PAY content error: %v", err)
			// Release the idempotency key so a later callback can retry.
			ctrl.rdb.Del(ctx, key)
			return
		}
		eventMsg := model.EventMessage{
			MessageId:        util.GenerateUUID(),
			EventMessageType: string(enums.PRODUCT_ORDER_PAY),
			BizId:            outTradeNo,
			AccountNo:        accountNo,
			Content:          content,
		}
		if err := ctrl.rmq.PublishJSON("order.event.exchange", "order.update.traffic.routing.key", eventMsg); err != nil {
			log.Printf("[MQ] publish PRODUCT_ORDER_PAY error: %v", err)
			ctrl.rdb.Del(ctx, key)
		} else {
			log.Printf("[Callback] published PRODUCT_ORDER_PAY for order: %s", outTradeNo)
			return
		}
	}

	// Fallback: update order directly when MQ is unavailable
	// Query both sharded tables since we don't know accountNo here
	if ctrl.db != nil {
		updated := false
		for _, tbl := range []string{"product_order_0", "product_order_1"} {
			result := ctrl.db.Table(tbl).
				Where("out_trade_no = ? AND state = ?", outTradeNo, string(enums.ORDER_NEW)).
				Update("state", string(enums.ORDER_PAY))
			if result.Error != nil {
				log.Printf("[Callback] direct order update error on %s: %v", tbl, result.Error)
			} else if result.RowsAffected > 0 {
				log.Printf("[Callback] order marked as PAY (direct): %s on %s", outTradeNo, tbl)
				updated = true
				break
			}
		}
		if !updated {
			log.Printf("[Callback] order not found or already processed: %s", outTradeNo)
		}
	}
}

// xmlToMap parses an XML string into a map for signature verification.
func xmlToMap(xmlStr string) map[string]string {
	result := make(map[string]string)
	decoder := xml.NewDecoder(strings.NewReader(xmlStr))
	var currentTag string
	for {
		tok, err := decoder.Token()
		if err != nil {
			break
		}
		switch t := tok.(type) {
		case xml.StartElement:
			currentTag = t.Name.Local
		case xml.CharData:
			if currentTag != "" {
				result[currentTag] = string(t)
				currentTag = ""
			}
		}
	}
	return result
}
