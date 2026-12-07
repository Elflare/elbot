package output

import (
	"strings"
	"testing"
)

func TestExplicitMediaSource(t *testing.T) {
	id := "media:" + strings.Repeat("a", 64)
	var message MessageSegment
	if err := DecodeJSON([]byte(`{"type":"image","media":"`+id+`"}`), &message); err != nil {
		t.Fatal(err)
	}
	messages, err := BuildMessageSegments([]MessageSegment{message}, "")
	if err != nil || len(messages) != 1 || messages[0].Source.MediaID != id {
		t.Fatal(messages, err)
	}
	for _, kind := range []string{"image", "file", "record"} {
		var spec Segment
		if err := DecodeJSON([]byte(`{"kind":"`+kind+`","media":"`+id+`"}`), &spec); err != nil {
			t.Fatal(err)
		}
		outputs, err := BuildGroup(Group{Outputs: []Segment{spec}}, BuildOptions{})
		if err != nil || len(outputs) != 1 || outputs[0].Source.MediaID != id {
			t.Fatal(outputs, err)
		}
	}
	messages, err = BuildMessageSegments([]MessageSegment{{Type: "image", Path: id}, {Type: "text", Text: id}}, "")
	if err != nil || len(messages) != 2 || messages[0].Source.Path != id || messages[0].Source.MediaID != "" || messages[1].Text != id || messages[1].Source.MediaID != "" {
		t.Fatal(messages, err)
	}
}

func TestExplicitMediaSourceRejectsInvalidFields(t *testing.T) {
	id := "media:" + strings.Repeat("a", 64)
	for _, spec := range []MessageSegment{
		{Type: "text", MediaID: id}, {Type: "image", URL: id}, {Type: "image", Base64: id},
		{Type: "image", MediaID: "media:bad"}, {Type: "image", MediaID: id, Path: "image.png"},
	} {
		if _, err := BuildMessageSegments([]MessageSegment{spec}, ""); err == nil {
			t.Fatalf("accepted %#v", spec)
		}
	}
	for _, spec := range []Segment{
		{Kind: "text", MediaID: id}, {Kind: "at", UserID: "1", MediaID: id}, {Kind: "image", URL: id}, {Kind: "image", Base64: id},
		{Kind: "file", MediaID: "media:bad"}, {Kind: "image", MediaID: id, URL: "https://example.test/image.png"},
	} {
		if _, err := BuildGroup(Group{Outputs: []Segment{spec}}, BuildOptions{}); err == nil {
			t.Fatalf("accepted %#v", spec)
		}
	}
}
