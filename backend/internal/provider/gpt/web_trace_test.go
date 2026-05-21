package gpt

import (
	"strings"
	"testing"
)

func TestExtractWebImageToolIDs(t *testing.T) {
	raw := `{
		"conversation_id":"conv_123",
		"messages":[
			{
				"message":{
					"author":{"role":"tool"},
					"metadata":{"async_task_type":"image_gen"},
					"content":{
						"content_type":"multimodal_text",
						"parts":[
							{"asset_pointer":"file-service://file_abc12345"},
							{"asset_pointer":"sediment://sed_xyz98765"},
							"file-service://file_def67890"
						]
					}
				}
			}
		]
	}`
	fileIDs, sedimentIDs := extractWebImageToolIDs([]byte(raw))
	if len(fileIDs) != 2 {
		t.Fatalf("expected 2 file ids, got %v", fileIDs)
	}
	if len(sedimentIDs) != 1 || sedimentIDs[0] != "sed_xyz98765" {
		t.Fatalf("expected sediment id, got %v", sedimentIDs)
	}
}

func TestParseWebImageSSE(t *testing.T) {
	raw := strings.NewReader(strings.Join([]string{
		`data: {"type":"server_ste_metadata","conversation_id":"conv_456","metadata":{"tool_invoked":true,"turn_use_case":"image"}}`,
		"",
		`data: {"type":"response.completed","response":{"output":[{"type":"image_generation_call","result":"ZmFrZS1iNjQ=","output_format":"png"}]}}`,
		"",
	}, "\n"))

	conversationID, fileIDs, sedimentIDs, directURLs, lastText, err := parseWebImageSSE(raw)
	if err != nil {
		t.Fatalf("parseWebImageSSE error: %v", err)
	}
	if conversationID != "conv_456" {
		t.Fatalf("unexpected conversation id: %s", conversationID)
	}
	if len(fileIDs) != 0 || len(sedimentIDs) != 0 {
		t.Fatalf("unexpected ids: file=%v sediment=%v", fileIDs, sedimentIDs)
	}
	if len(directURLs) != 1 {
		t.Fatalf("expected 1 direct url, got %v", directURLs)
	}
	if lastText != "" {
		t.Fatalf("unexpected text: %q", lastText)
	}
}

func TestParseCompletedResponseWithTraceImageResultStillSucceeds(t *testing.T) {
	raw := strings.NewReader(strings.Join([]string{
		`data: {"type":"response.output_item.done","item":{"type":"reasoning","id":"rs_1"}}`,
		"",
		`data: {"type":"response.completed","response":{"output":[{"type":"image_generation_call","result":"ZmFrZS1iNjQ=","output_format":"png","size":"1536x1024"}]}}`,
		"",
	}, "\n"))

	completed, trace, err := parseCompletedResponseWithTrace(raw)
	if err != nil {
		t.Fatalf("parseCompletedResponseWithTrace error: %v", err)
	}
	if completed == nil || len(completed.Response.Output) != 1 {
		t.Fatalf("completed output = %#v, want one image output", completed)
	}
	imageData, imageURL := outputImagePayload(completed.Response.Output[0])
	if imageData != "ZmFrZS1iNjQ=" || imageURL != "" {
		t.Fatalf("image payload = (%q, %q), want base64 image", imageData, imageURL)
	}
	if trace.EventCount != 2 {
		t.Fatalf("event count = %d, want 2", trace.EventCount)
	}
	if trace.ImageCandidates != 1 {
		t.Fatalf("image candidates = %d, want 1", trace.ImageCandidates)
	}
	if !containsString(trace.EventTypes, "response.completed") {
		t.Fatalf("event types = %v, want response.completed", trace.EventTypes)
	}
	if !containsString(trace.OutputTypes, "image_generation_call") {
		t.Fatalf("output types = %v, want image_generation_call", trace.OutputTypes)
	}
}

func TestParseCompletedResponseWithTraceCodexImageLimitText(t *testing.T) {
	limitText := "You've hit the free plan limit for image generation requests. You can create more images when the limit resets in 20 hours and 22 minutes."
	raw := strings.NewReader(strings.Join([]string{
		`data: {"type":"response.output_text.done","text":"` + limitText + `"}`,
		"",
		`data: {"type":"response.completed","response":{"output":[{"type":"message","content":[{"type":"output_text","text":"` + limitText + `"}]}]}}`,
		"",
	}, "\n"))

	completed, trace, err := parseCompletedResponseWithTrace(raw)
	if err != nil {
		t.Fatalf("parseCompletedResponseWithTrace error: %v", err)
	}
	if completed == nil || len(completed.Response.Output) != 1 {
		t.Fatalf("completed output = %#v, want one message output", completed)
	}
	if trace.ImageCandidates != 0 {
		t.Fatalf("image candidates = %d, want 0", trace.ImageCandidates)
	}
	if !strings.Contains(trace.TextExcerpt, "free plan limit") {
		t.Fatalf("trace text = %q, want free plan limit", trace.TextExcerpt)
	}
	msg, ok := codexImageLimitFailure(trace.TextExcerpt)
	if !ok {
		t.Fatalf("codexImageLimitFailure ok = false, trace = %q", trace.TextExcerpt)
	}
	if !strings.Contains(msg, "gpt image2 codex image_limit") {
		t.Fatalf("codex image limit message = %q", msg)
	}
}

func TestParseCompletedResponseWithTraceTextInsteadOfImage(t *testing.T) {
	raw := strings.NewReader(strings.Join([]string{
		`data: {"type":"response.completed","response":{"output":[{"type":"message","content":[{"type":"output_text","text":"I can help write a better prompt, but I did not create an image."}]}]}}`,
		"",
	}, "\n"))

	completed, trace, err := parseCompletedResponseWithTrace(raw)
	if err != nil {
		t.Fatalf("parseCompletedResponseWithTrace error: %v", err)
	}
	if completed == nil {
		t.Fatal("completed = nil")
	}
	if trace.ImageCandidates != 0 {
		t.Fatalf("image candidates = %d, want 0", trace.ImageCandidates)
	}
	if !strings.Contains(trace.TextExcerpt, "did not create an image") {
		t.Fatalf("trace text = %q, want diagnostic text", trace.TextExcerpt)
	}
	msg := codexNoImageFailureMessage(completed, trace)
	if !strings.Contains(msg, "returned text instead of image") {
		t.Fatalf("failure message = %q, want text instead of image", msg)
	}
}

func TestParseWebImageSSEReturnsContentPolicyRejection(t *testing.T) {
	raw := strings.NewReader(strings.Join([]string{
		`data: {"type":"server_ste_metadata","conversation_id":"conv_rejected","metadata":{"turn_use_case":"image"}}`,
		"",
		`data: {"message":{"author":{"role":"assistant"},"content":{"content_type":"text","parts":["非常抱歉，生成的图片可能违反了我们的内容政策。如果你认为此判断有误，请重试或修改提示语。"]}}}`,
		"",
	}, "\n"))

	_, _, _, _, _, err := parseWebImageSSE(raw)
	if err == nil {
		t.Fatal("parseWebImageSSE error = nil, want content policy rejection")
	}
	rejection, ok := asWebImageRejectionError(err)
	if !ok {
		t.Fatalf("parseWebImageSSE error = %v, want web image rejection", err)
	}
	if rejection.ConversationID != "conv_rejected" {
		t.Fatalf("conversation id = %q, want conv_rejected", rejection.ConversationID)
	}
	if rejection.Category != "content_policy" {
		t.Fatalf("category = %q, want content_policy", rejection.Category)
	}
	if !strings.Contains(rejection.Excerpt, "内容政策") {
		t.Fatalf("excerpt = %q, want policy text", rejection.Excerpt)
	}
}

func TestParseWebImageSSEReturnsImageLimitRejection(t *testing.T) {
	raw := strings.NewReader(strings.Join([]string{
		`data: {"type":"server_ste_metadata","conversation_id":"conv_limit","metadata":{"turn_use_case":"image"}}`,
		"",
		`data: {"message":{"author":{"role":"assistant"},"content":{"content_type":"text","parts":["You've hit the free plan limit for image generation requests. You can create more images when the limit resets in 20 hours and 22 minutes."]}}}`,
		"",
	}, "\n"))

	_, _, _, _, _, err := parseWebImageSSE(raw)
	if err == nil {
		t.Fatal("parseWebImageSSE error = nil, want image limit rejection")
	}
	rejection, ok := asWebImageRejectionError(err)
	if !ok {
		t.Fatalf("parseWebImageSSE error = %v, want web image rejection", err)
	}
	if rejection.ConversationID != "conv_limit" {
		t.Fatalf("conversation id = %q, want conv_limit", rejection.ConversationID)
	}
	if rejection.Category != "image_limit" {
		t.Fatalf("category = %q, want image_limit", rejection.Category)
	}
	if !strings.Contains(err.Error(), "chatgpt_web_image_limit") {
		t.Fatalf("error = %q, want chatgpt_web_image_limit", err.Error())
	}
}

func TestDetectChatGPTImageRejectionRawChecksAssistantText(t *testing.T) {
	raw := []byte(`{
		"mapping":{
			"user_msg":{"message":{"author":{"role":"user"},"content":{"content_type":"text","parts":["解释一下 content policy"]}}},
			"assistant_msg":{"message":{"author":{"role":"assistant"},"content":{"content_type":"text","parts":["I'm sorry, I can't generate that image because it may violate our content policy."]}}}
		}
	}`)

	rejection, ok := detectChatGPTImageRejectionRaw(raw)
	if !ok {
		t.Fatal("detectChatGPTImageRejectionRaw() ok = false, want true")
	}
	if rejection.Category != "content_policy" {
		t.Fatalf("category = %q, want content_policy", rejection.Category)
	}
	if !strings.Contains(strings.ToLower(rejection.Excerpt), "content policy") {
		t.Fatalf("excerpt = %q, want content policy text", rejection.Excerpt)
	}
}

func TestParseWebImageSSEIgnoresUploadedReferenceIDs(t *testing.T) {
	raw := strings.NewReader(strings.Join([]string{
		`data: {"conversation_id":"conv_ref","message":{"author":{"role":"user"},"content":{"content_type":"multimodal_text","parts":[{"asset_pointer":"file-service://file_reference12345"},"make it transparent"]}}}`,
		"",
	}, "\n"))

	conversationID, fileIDs, sedimentIDs, directURLs, _, err := parseWebImageSSE(raw)
	if err != nil {
		t.Fatalf("parseWebImageSSE error: %v", err)
	}
	if conversationID != "conv_ref" {
		t.Fatalf("unexpected conversation id: %s", conversationID)
	}
	if len(fileIDs) != 0 || len(sedimentIDs) != 0 || len(directURLs) != 0 {
		t.Fatalf("reference image should not be treated as output: file=%v sediment=%v urls=%v", fileIDs, sedimentIDs, directURLs)
	}
}

func TestExtractWebImageToolIDsAcceptsAssistantImageMessages(t *testing.T) {
	raw := []byte(`{
		"conversation_id":"conv_assistant",
		"messages":[
			{
				"message":{
					"author":{"role":"assistant"},
					"metadata":{"async_task_type":"image_generation"},
					"content":{
						"content_type":"multimodal_text",
						"parts":[
							{"kind":"text","text":"done"},
							{"nested":{"asset_pointer":"file-service://file_out123456"}},
							["sediment://sed_out987654"]
						]
					}
				}
			}
		]
	}`)
	fileIDs, sedimentIDs := extractWebImageToolIDs(raw)
	if len(fileIDs) != 1 || fileIDs[0] != "file_out123456" {
		t.Fatalf("expected assistant image file id, got %v", fileIDs)
	}
	if len(sedimentIDs) != 1 || sedimentIDs[0] != "sed_out987654" {
		t.Fatalf("expected assistant sediment id, got %v", sedimentIDs)
	}
}

func TestExtractWebImageToolIDsAcceptsPollMappingImageAssetPointer(t *testing.T) {
	raw := []byte(`{
		"conversation_id":"conv_poll",
		"mapping":{
			"tool_msg":{
				"message":{
					"id":"tool_msg",
					"author":{"role":"tool","name":"image_gen"},
					"content":{
						"content_type":"multimodal_text",
						"parts":[{
							"content_type":"image_asset_pointer",
							"asset_pointer":"sediment://file_00000000c2f071fd831980dea5998730",
							"size_bytes":2365220,
							"width":1448,
							"height":1086,
							"metadata":{"generation":{"gen_id":"gen_123","gen_size_v2":"24"}}
						}]
					},
					"status":"finished_successfully",
					"metadata":{"image_gen_title":"Rainy road through misty countryside"}
				}
			}
		}
	}`)
	fileIDs, sedimentIDs := extractWebImageToolIDs(raw)
	if len(fileIDs) != 0 {
		t.Fatalf("expected no file ids from sediment pointer, got %v", fileIDs)
	}
	if len(sedimentIDs) != 1 || sedimentIDs[0] != "file_00000000c2f071fd831980dea5998730" {
		t.Fatalf("expected poll sediment id, got %v", sedimentIDs)
	}
}

func TestExtractWebImageIDsRawFallbackKeepsSedimentSeparate(t *testing.T) {
	raw := `{"asset_pointer":"sediment://file_00000000c2f071fd831980dea5998730","other":"file-service://file_direct12345"}`
	_, fileIDs, sedimentIDs, _ := extractWebImageIDs(raw)
	if len(fileIDs) != 1 || fileIDs[0] != "file_direct12345" {
		t.Fatalf("expected only direct file-service id, got %v", fileIDs)
	}
	if len(sedimentIDs) != 1 || sedimentIDs[0] != "file_00000000c2f071fd831980dea5998730" {
		t.Fatalf("expected sediment id, got %v", sedimentIDs)
	}
}

func TestWebImageMessageContentReferenceOrder(t *testing.T) {
	content, metadata := webImageMessageContent("make it transparent", []webUploadMeta{{
		FileID:        "file_ref123456",
		LibraryFileID: "libfile_ref123456",
		FileName:      "image_1.png",
		Mime:          "image/png",
		FileSize:      1234,
		Width:         512,
		Height:        512,
	}})

	if content["content_type"] != "multimodal_text" {
		t.Fatalf("unexpected content type: %v", content["content_type"])
	}
	parts, ok := content["parts"].([]any)
	if !ok || len(parts) != 2 {
		t.Fatalf("unexpected parts: %#v", content["parts"])
	}
	ref, ok := parts[0].(map[string]any)
	if !ok || ref["asset_pointer"] != "sediment://file_ref123456" {
		t.Fatalf("reference image should be first, got %#v", parts[0])
	}
	if parts[1] != "make it transparent" {
		t.Fatalf("prompt should be last, got %#v", parts[1])
	}
	attachments, ok := metadata["attachments"].([]map[string]any)
	if !ok || len(attachments) != 1 || attachments[0]["id"] != "file_ref123456" {
		t.Fatalf("unexpected attachments: %#v", metadata["attachments"])
	}
	if attachments[0]["source"] != "library" || attachments[0]["library_file_id"] != "libfile_ref123456" {
		t.Fatalf("unexpected attachment metadata: %#v", attachments[0])
	}
}

func TestExtractWebImageDirectURLsIgnoresChatGPTStaticAssets(t *testing.T) {
	raw := `{
		"url":"https://openaiassets.blob.core.windows.net/$web/chatgpt/filled-plus-icon.png",
		"image":"https://files.oaiusercontent.com/file-real-output.png?se=1"
	}`
	urls := extractWebImageDirectURLs(raw)
	if len(urls) != 1 || !strings.Contains(urls[0], "files.oaiusercontent.com") {
		t.Fatalf("expected only generated asset URL, got %#v", urls)
	}
}

func TestRedactChatGPTWebResponseKeepsUsefulURLPath(t *testing.T) {
	raw := `{"upload_url":"https://blob.core.windows.net/container/input.png?sig=secret","url":"https://files.oaiusercontent.com/file-output.png?se=secret","authorization":"Bearer secret-token","image":"data:image/png;base64,ZmFrZQ=="}`

	got := redactChatGPTWebResponse(raw)
	if strings.Contains(got, "secret") || strings.Contains(got, "Bearer secret-token") || strings.Contains(got, "data:image/png") {
		t.Fatalf("redacted response still contains sensitive data: %s", got)
	}
	if !strings.Contains(got, "https://files.oaiusercontent.com/file-output.png") {
		t.Fatalf("redacted response should keep useful URL path, got %s", got)
	}
	if strings.Contains(got, "?se=") || strings.Contains(got, "?sig=") {
		t.Fatalf("redacted response should remove signed query params, got %s", got)
	}
}

func TestRedactChatGPTCodexResponseRemovesSecretsAndImageBodies(t *testing.T) {
	raw := `{
		"authorization":"Bearer secret-token",
		"access_token":"at-secret",
		"download_url":"https://blob.core.windows.net/container/output.png?sig=secret",
		"upload_url":"https://blob.core.windows.net/container/input.png?sig=secret",
		"url":"https://files.oaiusercontent.com/file-output.png?se=secret",
		"image":"data:image/png;base64,ZmFrZS1kYXRhLWJvZHk=",
		"result":"ZmFrZS1pbWFnZS1ieXRlcy1hcmUtbG9uZy1lbm91Z2g=",
		"b64_json":"ZmFrZS1pbWFnZS1ieXRlcy1hcmUtbG9uZy1lbm91Z2g=",
		"partial_image_b64":"ZmFrZS1pbWFnZS1ieXRlcy1hcmUtbG9uZy1lbm91Z2g="
	}`

	got := redactChatGPTCodexResponse(raw)
	for _, secret := range []string{"secret-token", "at-secret", "sig=secret", "?se=secret", "ZmFrZS1pbWFnZS1ieXRlcy1hcmUtbG9uZy1lbm91Z2g=", "data:image/png;base64"} {
		if strings.Contains(got, secret) {
			t.Fatalf("redacted codex response still contains %q: %s", secret, got)
		}
	}
	if !strings.Contains(got, "https://files.oaiusercontent.com/file-output.png") {
		t.Fatalf("redacted response should keep useful URL path, got %s", got)
	}
	if !strings.Contains(got, "<redacted_base64>") {
		t.Fatalf("redacted response should mark base64 image fields, got %s", got)
	}
}

func containsString(vals []string, want string) bool {
	for _, val := range vals {
		if val == want {
			return true
		}
	}
	return false
}
