package grok

import "testing"

func TestChatPayloadTemporaryEnv(t *testing.T) {
	t.Setenv("KLEIN_GROK_CHAT_TEMPORARY", "false")
	payload := NewWebClient("").chatPayload("hello", "grok-4.20-fast")
	if got := payload["temporary"]; got != false {
		t.Fatalf("temporary = %v, want false", got)
	}

	t.Setenv("KLEIN_GROK_CHAT_TEMPORARY", "true")
	payload = NewWebClient("").chatPayload("hello", "grok-4.20-fast")
	if got := payload["temporary"]; got != true {
		t.Fatalf("temporary = %v, want true", got)
	}
}
