// SPDX-License-Identifier: MPL-2.0

package sqs

import (
	"encoding/base64"
	"fmt"
	"strings"

	"github.com/wippyai/runtime/api/payload"
)

// marshalBody serializes a payload to wire bytes in the given codec format.
// SQS requires a non-empty body, so nil payloads are rejected by the driver
// before reaching this helper.
func marshalBody(tc payload.Transcoder, codec string, p payload.Payload) ([]byte, error) {
	if p == nil {
		return nil, fmt.Errorf("sqs: message body is required")
	}
	encoded, err := tc.Transcode(p, codec)
	if err != nil {
		return nil, fmt.Errorf("transcode to %s: %w", codec, err)
	}
	switch v := encoded.Data().(type) {
	case []byte:
		return v, nil
	case string:
		return []byte(v), nil
	default:
		return nil, fmt.Errorf("codec %s: expected []byte or string, got %T", codec, v)
	}
}

// SQS message bodies are Unicode text. A multi-byte ASCII prefix cannot
// be a single MessagePack value, since its first byte is a positive fixint.
const msgpackNamespace = "wippy:msgpack:"
const msgpackPrefix = msgpackNamespace + "v1:"

func encodeBody(codec string, body []byte) string {
	if codec == payload.MsgPack {
		return msgpackPrefix + base64.StdEncoding.EncodeToString(body)
	}
	return string(body)
}

func decodeBody(codec, body string) ([]byte, error) {
	if codec == payload.MsgPack && strings.HasPrefix(body, msgpackNamespace) {
		encoded, ok := strings.CutPrefix(body, msgpackPrefix)
		if !ok || encoded == "" || strings.ContainsAny(encoded, "\r\n") {
			return nil, fmt.Errorf("invalid MessagePack envelope")
		}
		return base64.StdEncoding.Strict().DecodeString(encoded)
	}
	// Preserve unmarked payloads from older senders.
	return []byte(body), nil
}
