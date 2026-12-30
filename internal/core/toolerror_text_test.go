package core

import "testing"

func TestToolErrorTextDetectionAndStrip(t *testing.T) {
	if !IsToolErrorOnlyText(`⚠ Could not execute tool(s): "chat_id": expected integer, got string`) {
		t.Fatal("chat_id error not detected")
	}
	if !IsToolErrorOnlyText(`⚠ Could not execute tool(s): "arguments": expected object, got string (not valid JSON)`) {
		t.Fatal("arguments error not detected")
	}
	if IsToolErrorOnlyText("查到了\n⚠ Could not execute tool(s): x") {
		t.Fatal("mixed reply should not be error-only")
	}
	if got := StripToolErrorText("結論\n\n⚠ Could not execute tool(s): \"chat_id\": expected integer, got string"); got != "結論" {
		t.Fatalf("strip=%q", got)
	}
}
