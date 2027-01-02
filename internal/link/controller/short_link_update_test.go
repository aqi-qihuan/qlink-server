package controller

import (
	"encoding/json"
	"testing"

	"github.com/aqi/qlink-server/internal/link/request"
	"github.com/stretchr/testify/require"
)

func TestUpdateEventContentCarriesMappingID(t *testing.T) {
	req := request.ShortLinkUpdateRequest{}
	require.NoError(t, json.Unmarshal([]byte(`{"mappingId":"650131277604717002","groupId":"650131277604717001","code":"ab1c2d0","title":"new","originalUrl":"https://example.com/new"}`), &req))

	raw, err := json.Marshal(updateEventContent(req, 1001))
	require.NoError(t, err)

	// The consumer unmarshals the MQ payload into ShortLinkUpdateRequest, whose
	// id field is tagged "mappingId" — it must round-trip through the event.
	var consumed request.ShortLinkUpdateRequest
	require.NoError(t, json.Unmarshal(raw, &consumed))
	require.Equal(t, int64(650131277604717002), int64(consumed.ID))
	require.Equal(t, int64(650131277604717001), int64(consumed.GroupID))
	require.Equal(t, "ab1c2d0", consumed.Code)
	require.Equal(t, "new", consumed.Title)
}
