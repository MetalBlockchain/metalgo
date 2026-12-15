// Copyright (C) 2019, Ava Labs, Inc. All rights reserved.
// See the file LICENSE for licensing terms.

package common

import (
	"encoding/json"
	"testing"

	"github.com/MetalBlockchain/metalgo/ids"
	"github.com/stretchr/testify/require"
)

func TestRequestJSONMarshal(t *testing.T) {
	requestMap := map[Request]ids.ID{
		{
			NodeID:    ids.GenerateTestNodeID(),
			RequestID: 12345,
		}: ids.GenerateTestID(),
	}
	_, err := json.Marshal(requestMap)
	require.NoError(t, err)
}
