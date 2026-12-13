package agent

import (
	"encoding/json"
	"strconv"
	"strings"
)

func containsAll(text string, parts ...string) bool {
	for _, part := range parts {
		if !strings.Contains(text, part) {
			return false
		}
	}
	return true
}

func rpcIDForTest(id int64) rpcID {
	return rpcID{present: true, raw: json.RawMessage(strconv.FormatInt(id, 10))}
}
