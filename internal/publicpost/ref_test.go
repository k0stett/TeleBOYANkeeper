package publicpost

import "testing"

func TestParseURL(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name string
		raw  string
		want Ref
	}{
		{name: "canonical", raw: "https://t.me/example_channel/12345", want: Ref{Username: "example_channel", MessageID: 12345}},
		{name: "telegram alias", raw: "https://telegram.me/Example_Channel/42?single", want: Ref{Username: "example_channel", MessageID: 42}},
		{name: "web preview path", raw: "https://t.me/s/public_name/99#fragment", want: Ref{Username: "public_name", MessageID: 99}},
		{name: "surrounding punctuation", raw: "https://t.me/example_channel/12345).", want: Ref{Username: "example_channel", MessageID: 12345}},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			got, err := ParseURL(test.raw)
			if err != nil || got != test.want {
				t.Fatalf("ParseURL() = %#v, %v; want %#v", got, err, test.want)
			}
		})
	}
}

func TestParseURLRejectsUnsafeAndNonPostLinks(t *testing.T) {
	t.Parallel()
	for _, raw := range []string{
		"http://t.me/example_channel/12345",
		"https://evil.example/t.me/example_channel/12345",
		"https://t.me@evil.example/example_channel/12345",
		"https://t.me:443/example_channel/12345",
		"https://t.me/c/123456/7",
		"https://t.me/+invite",
		"https://t.me/joinchat/invite",
		"https://t.me/example_channel/12345/extra",
		"https://t.me/example_channel%2fextra/12345",
		"https://t.me/example_channel/0",
		"https://t.me/example_channel/-1",
		"https://t.me/example_channel/9223372036854775808",
		"https://t.me/abc/1",
	} {
		raw := raw
		t.Run(raw, func(t *testing.T) {
			if got, err := ParseURL(raw); err == nil {
				t.Fatalf("ParseURL(%q) = %#v, want error", raw, got)
			}
		})
	}
}

func TestFindOne(t *testing.T) {
	t.Parallel()
	want := Ref{Username: "example_channel", MessageID: 12345}
	got, ok := FindOne("Посмотрите https://t.me/example_channel/12345 — кажется, это баян")
	if !ok || got != want {
		t.Fatalf("FindOne() = %#v, %v; want %#v, true", got, ok, want)
	}
	got, ok = FindOne("https://t.me/example_channel/12345", "дубль https://telegram.me/example_channel/12345?single")
	if !ok || got != want {
		t.Fatalf("repeated FindOne() = %#v, %v; want %#v, true", got, ok, want)
	}
	if got, ok = FindOne("https://t.me/example_channel/12345 https://t.me/another_channel/7"); ok || got != (Ref{}) {
		t.Fatalf("ambiguous FindOne() = %#v, %v; want zero, false", got, ok)
	}
	if _, ok = FindOne("https://example.com/image.jpg"); ok {
		t.Fatal("non-Telegram link was accepted")
	}
}

func TestWidgetURLForcesSinglePost(t *testing.T) {
	t.Parallel()
	ref := Ref{Username: "example_channel", MessageID: 12345}
	if got, want := ref.WidgetURL(), "https://t.me/example_channel/12345?embed=1&mode=tme&single=1"; got != want {
		t.Fatalf("WidgetURL() = %q, want %q", got, want)
	}
}
