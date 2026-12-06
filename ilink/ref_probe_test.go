package ilink

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"log"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/fastclaw-ai/weclaw/config"
)

func TestDescribeRefShapeHidesContentKeepsIDs(t *testing.T) {
	raw := json.RawMessage(`{"title":"秘密摘要","svr_id":"7518691007733062920",
		"message_item":{"type":1,"msg_id":18446744073709551615,"text_item":{"text":"私密内容"}},
		"partial_text":{"start":"开头","startindex":3,"quotemd5":"abc123"}}`)
	got := describeRefShape(raw)
	for _, leak := range []string{"秘密摘要", "私密内容", "开头"} {
		if strings.Contains(got, leak) {
			t.Fatalf("shape leaks content %q: %s", leak, got)
		}
	}
	for _, want := range []string{
		`svr_id:str("7518691007733062920")`,
		`msg_id:num(18446744073709551615)`,
		`type:num(1)`,
		`title:str(len=4)`,
		`text:str(len=4)`,
		`start:str(len=2)`,
		`startindex:num(3)`,
		`quotemd5:str("abc123")`,
	} {
		if !strings.Contains(got, want) {
			t.Fatalf("shape missing %q: %s", want, got)
		}
	}
}

func TestWeixinMessageDecodesRefMsg(t *testing.T) {
	var msg WeixinMessage
	body := `{"message_id":1,"item_list":[{"type":1,"text_item":{"text":"hi"},"ref_msg":{"svr_id":"9"}}]}`
	if err := json.Unmarshal([]byte(body), &msg); err != nil {
		t.Fatal(err)
	}
	if got := describeRefShape(msg.ItemList[0].RefMsg); got != `{svr_id:str("9")}` {
		t.Fatalf("unexpected shape: %s", got)
	}
}

func TestDescribeRefShapeInvalid(t *testing.T) {
	if got := describeRefShape(json.RawMessage(`{bad`)); got != "invalid(len=4)" {
		t.Fatalf("unexpected: %s", got)
	}
}

func TestGetUpdatesRawQuoteProbePreservesUnknownFieldsAndRedactsValues(t *testing.T) {
	owner := config.OwnerUserIDs()[0]
	body := fmt.Sprintf(`{
		"ret":0,"get_updates_buf":"SECRET_SYNC",
		"response_extra":[{"label":"SECRET_METADATA"},{"offset":314159}],
		"msgs":[{
			"message_id":"123","from_user_id":%q,"context_token":"SECRET_CONTEXT",
			"new_outer_selection":{"range":[{"begin":2},{"end":5}],"text":"SECRET_SELECTION","message_id":"SECRET_NESTED_ID"},
			"item_list":[
				{"type":1,"text_item":{"text":"SECRET_BODY"}},
				{"type":1,"ref_msg":{"message_item":{"msg_id":"999"},"extra_quote_field":{"text":"SECRET_QUOTE"}}}
			]
		},{"message_id":"456","from_user_id":"stranger","NON_OWNER_ONLY_FIELD":"SECRET_OTHER_USER",
			"item_list":[{"type":1,"ref_msg":{"svr_id":"888"}}]}]
	}`, owner)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/ilink/bot/getupdates" {
			t.Errorf("unexpected request path %s", r.URL.Path)
		}
		fmt.Fprint(w, body)
	}))
	defer srv.Close()
	var logs bytes.Buffer
	previous := log.Writer()
	log.SetOutput(&logs)
	defer log.SetOutput(previous)
	c := NewClient(&Credentials{BotToken: "SECRET_BOT_TOKEN", ILinkBotID: "test-bot", BaseURL: srv.URL})
	resp, err := c.GetUpdates(context.Background(), "request-sync")
	if err != nil {
		t.Fatal(err)
	}
	if resp.GetUpdatesBuf != "SECRET_SYNC" || len(resp.Msgs) != 2 ||
		resp.Msgs[0].ItemList[0].TextItem.Text != "SECRET_BODY" ||
		len(resp.Msgs[0].ItemList[1].RefMsg) == 0 {
		t.Fatal("probe changed normal response decoding")
	}
	got := logs.String()
	if strings.Count(got, "[raw-quote-probe]") != 1 {
		t.Fatalf("want exactly one owner quote probe, got %q", got)
	}
	for _, want := range []string{
		"message_id=123", "envelope_shape=", "message_shape=",
		`"response_extra"`, `"offset":"num(len=6)"`,
		`"new_outer_selection"`, `"range"`, `"end":"num(len=1)"`,
		`"extra_quote_field"`, `"context_token":"str(len=14)"`,
	} {
		if !strings.Contains(got, want) {
			t.Errorf("missing raw field structure %q in %s", want, got)
		}
	}
	for _, leak := range []string{"SECRET_", "314159", "NON_OWNER_ONLY_FIELD", owner, "stranger"} {
		if strings.Contains(got, leak) {
			t.Errorf("raw probe leaked %q: %s", leak, got)
		}
	}
}

func TestGetUpdatesRawQuoteProbeScope(t *testing.T) {
	owner := config.OwnerUserIDs()[0]
	quoted := `[ {"type":1,"ref_msg":{"message_item":{"msg_id":"999"}}} ]`
	cases := []struct {
		name, sender, items, path string
		want                      bool
	}{
		{"owner quote", owner, quoted, "/ilink/bot/getupdates", true},
		{"non owner quote", "stranger", quoted, "/ilink/bot/getupdates", false},
		{"missing sender", "", quoted, "/ilink/bot/getupdates", false},
		{"owner plain text", owner, `[{"type":1,"text_item":{"text":"SECRET_PLAIN"}}]`, "/ilink/bot/getupdates", false},
		{"null ref", owner, `[{"type":1,"ref_msg":null}]`, "/ilink/bot/getupdates", false},
		{"other endpoint", owner, quoted, "/ilink/bot/sendmessage", false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			body := fmt.Sprintf(`{"ret":0,"msgs":[{"message_id":123,"from_user_id":%q,"item_list":%s}]}`, tc.sender, tc.items)
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				fmt.Fprint(w, body)
			}))
			defer srv.Close()
			var logs bytes.Buffer
			previous := log.Writer()
			log.SetOutput(&logs)
			defer log.SetOutput(previous)
			c := NewClient(&Credentials{ILinkBotID: "test-bot", BaseURL: srv.URL})
			var resp GetUpdatesResponse
			if err := c.doPost(context.Background(), tc.path, GetUpdatesRequest{}, &resp); err != nil {
				t.Fatal(err)
			}
			if got := strings.Contains(logs.String(), "[raw-quote-probe]"); got != tc.want {
				t.Fatalf("probe=%v want=%v logs=%s", got, tc.want, logs.String())
			}
		})
	}
}
