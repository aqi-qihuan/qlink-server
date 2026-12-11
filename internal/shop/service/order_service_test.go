package service

import (
	"testing"

	"github.com/aqi/qlink-server/internal/common/enums"
	"github.com/stretchr/testify/assert"
)

// TestIsPayStatusSuccess: only explicitly successful statuses count as paid.
// Regression guard for P0-3: an unknown status must never be treated as success.
func TestIsPayStatusSuccess(t *testing.T) {
	cases := []struct {
		name    string
		payType string
		status  string
		want    bool
	}{
		{"ali success", string(enums.PAY_ALI), "TRADE_SUCCESS", true},
		{"ali finished", string(enums.PAY_ALI), "TRADE_FINISHED", true},
		{"ali waiting", string(enums.PAY_ALI), "WAIT_BUYER_PAY", false},
		{"ali empty", string(enums.PAY_ALI), "", false},
		{"ali unknown", string(enums.PAY_ALI), "SOMETHING_ELSE", false},
		{"wechat success", string(enums.PAY_WECHAT), "SUCCESS", true},
		{"wechat notpay", string(enums.PAY_WECHAT), "NOTPAY", false},
		{"wechat unknown", string(enums.PAY_WECHAT), "REFUND", false},
		{"jd always false", string(enums.PAY_JD), "SUCCESS", false},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			assert.Equal(t, c.want, isPayStatusSuccess(c.payType, c.status))
		})
	}
}

// TestIsPayStatusUnpaid: only explicitly unpaid/closed statuses may lead to
// cancellation. Empty/unknown statuses must return false so closeProductOrder
// defers to MQ retry instead of killing a possibly-paid order.
func TestIsPayStatusUnpaid(t *testing.T) {
	cases := []struct {
		name    string
		payType string
		status  string
		want    bool
	}{
		{"ali closed", string(enums.PAY_ALI), "TRADE_CLOSED", true},
		{"ali not exist", string(enums.PAY_ALI), "TRADE_NOT_EXIST", true},
		{"ali waiting", string(enums.PAY_ALI), "WAIT_BUYER_PAY", true},
		{"ali success", string(enums.PAY_ALI), "TRADE_SUCCESS", false},
		{"ali empty", string(enums.PAY_ALI), "", false},
		{"wechat notpay", string(enums.PAY_WECHAT), "NOTPAY", true},
		{"wechat closed", string(enums.PAY_WECHAT), "CLOSED", true},
		{"wechat revoked", string(enums.PAY_WECHAT), "REVOKED", true},
		{"wechat payerror", string(enums.PAY_WECHAT), "PAYERROR", true},
		{"wechat success", string(enums.PAY_WECHAT), "SUCCESS", false},
		{"wechat unknown", string(enums.PAY_WECHAT), "REFUND", false},
		{"jd always false", string(enums.PAY_JD), "NOTPAY", false},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			assert.Equal(t, c.want, isPayStatusUnpaid(c.payType, c.status))
		})
	}
}
