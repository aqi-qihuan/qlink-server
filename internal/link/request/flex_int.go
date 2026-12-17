package request

import (
	"encoding/json"
	"fmt"
	"strconv"
)

// FlexInt64 accepts both JSON numbers and numeric strings. JavaScript cannot
// represent 64-bit snowflake IDs precisely as Number, so the UI sends them as
// strings; Go's default int64 decoding would reject those requests.
type FlexInt64 int64

func (f *FlexInt64) UnmarshalJSON(data []byte) error {
	var n int64
	if err := json.Unmarshal(data, &n); err == nil {
		*f = FlexInt64(n)
		return nil
	}
	var s string
	if err := json.Unmarshal(data, &s); err == nil {
		n, err = strconv.ParseInt(s, 10, 64)
		if err == nil {
			*f = FlexInt64(n)
			return nil
		}
	}
	return fmt.Errorf("FlexInt64: invalid int64 value %s", string(data))
}
