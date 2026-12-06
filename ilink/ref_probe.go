package ilink

import (
	"bytes"
	"encoding/json"
	"fmt"
	"log"
	"sort"
	"strings"

	"github.com/fastclaw-ai/weclaw/config"
)

// refProbeValueKeys are ID, enum and timestamp fields whose values are logged so
// they can be matched against stored messages; every other string/number is
// reduced to its length.
var refProbeValueKeys = map[string]bool{
	"svr_id": true, "msg_id": true, "message_id": true, "type": true,
	"create_time_ms": true, "update_time_ms": true,
	// partial_text offsets and digest: needed to confirm which index unit the
	// server uses; the quoted characters themselves stay reduced to lengths.
	"startindex": true, "endindex": true, "quotemd5": true,
}

// logRefMsgProbe logs the structure of quoted messages without logging chat content.
func logRefMsgProbe(botID string, msg WeixinMessage) {
	for i, item := range msg.ItemList {
		if len(item.RefMsg) == 0 {
			continue
		}
		log.Printf("[ref-probe] bot=%s message_id=%d item=%d type=%d shape=%s",
			botID, msg.MessageID, i, item.Type, describeRefShape(item.RefMsg))
	}
}

// describeRefShape renders a JSON value as its key/type/length skeleton.
func describeRefShape(raw json.RawMessage) string {
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.UseNumber()
	var v any
	if err := dec.Decode(&v); err != nil {
		return fmt.Sprintf("invalid(len=%d)", len(raw))
	}
	return shapeOf("", v)
}

func shapeOf(key string, v any) string {
	switch t := v.(type) {
	case map[string]any:
		keys := make([]string, 0, len(t))
		for k := range t {
			keys = append(keys, k)
		}
		sort.Strings(keys)
		parts := make([]string, 0, len(keys))
		for _, k := range keys {
			parts = append(parts, k+":"+shapeOf(k, t[k]))
		}
		return "{" + strings.Join(parts, ",") + "}"
	case []any:
		if len(t) == 0 {
			return "[]"
		}
		return fmt.Sprintf("[%d]%s", len(t), shapeOf(key, t[0]))
	case string:
		if refProbeValueKeys[key] {
			return fmt.Sprintf("str(%q)", t)
		}
		return fmt.Sprintf("str(len=%d)", len([]rune(t)))
	case json.Number:
		if refProbeValueKeys[key] {
			return "num(" + t.String() + ")"
		}
		return fmt.Sprintf("num(len=%d)", len(t.String()))
	case bool:
		return "bool"
	case nil:
		return "null"
	default:
		return "unknown"
	}
}

// logRawQuoteProbe inspects getupdates before typed decoding can discard new
// fields. Only owner quotes are logged; other users in the batch are excluded.
func logRawQuoteProbe(botID string, body []byte) {
	var envelope map[string]json.RawMessage
	if err := json.Unmarshal(body, &envelope); err != nil {
		return
	}
	var messages []json.RawMessage
	if err := json.Unmarshal(envelope["msgs"], &messages); err != nil {
		return
	}
	var envelopeShape string
	for _, raw := range messages {
		var header struct {
			FromUserID string    `json:"from_user_id"`
			MessageID  MessageID `json:"message_id"`
			ItemList   []struct {
				RefMsg json.RawMessage `json:"ref_msg"`
			} `json:"item_list"`
		}
		if err := json.Unmarshal(raw, &header); err != nil || !config.IsOwner(header.FromUserID) {
			continue
		}
		quoted := false
		for _, item := range header.ItemList {
			if len(item.RefMsg) > 0 && !bytes.Equal(bytes.TrimSpace(item.RefMsg), []byte("null")) {
				quoted = true
				break
			}
		}
		if !quoted {
			continue
		}
		if envelopeShape == "" {
			delete(envelope, "msgs")
			envelopeJSON, _ := json.Marshal(envelope)
			envelopeShape = describeRawQuoteShape(envelopeJSON)
		}
		log.Printf("[raw-quote-probe] bot=%s message_id=%d envelope_shape=%s message_shape=%s",
			botID, header.MessageID, envelopeShape, describeRawQuoteShape(raw))
	}
}

// describeRawQuoteShape retains every field and array element, including fields
// unknown to our structs. All strings and numbers are reduced to type/length;
// even familiar key names cannot expose text, tokens or nested credentials.
func describeRawQuoteShape(raw []byte) string {
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.UseNumber()
	var value any
	if err := dec.Decode(&value); err != nil {
		return fmt.Sprintf("invalid(len=%d)", len(raw))
	}
	data, _ := json.Marshal(redactRawQuoteValue(value))
	return string(data)
}

func redactRawQuoteValue(value any) any {
	switch v := value.(type) {
	case map[string]any:
		for key, item := range v {
			v[key] = redactRawQuoteValue(item)
		}
	case []any:
		for i, item := range v {
			v[i] = redactRawQuoteValue(item)
		}
	case string:
		return fmt.Sprintf("str(len=%d)", len([]rune(v)))
	case json.Number:
		return fmt.Sprintf("num(len=%d)", len(v.String()))
	}
	return value
}
