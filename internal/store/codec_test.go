package store

import (
	"math"
	"reflect"
	"strings"
	"testing"
)

func TestFeatureValueRoundTrip(t *testing.T) {
	want := Feature{PixelHash: strings.Repeat("ab", 32), PHash: math.MaxUint64, DHash: 0x0102030405060708}
	encoded, err := encodeFeatureValue(want)
	if err != nil {
		t.Fatal(err)
	}
	pixel, phash, dhash, err := decodeFeatureValue(encoded)
	if err != nil {
		t.Fatal(err)
	}
	if pixel != want.PixelHash || phash != want.PHash || dhash != want.DHash {
		t.Fatalf("round trip mismatch: got (%q, %x, %x), want (%q, %x, %x)", pixel, phash, dhash, want.PixelHash, want.PHash, want.DHash)
	}
}

func TestDecodeFeatureValueRejectsInvalidData(t *testing.T) {
	for _, value := range []string{"", "a|b", "a|not-hex|1", "a|1|not-hex", "a|1|2|3"} {
		if _, _, _, err := decodeFeatureValue(value); err == nil {
			t.Errorf("decodeFeatureValue(%q) unexpectedly succeeded", value)
		}
	}
}

func TestDMJobRoundTrip(t *testing.T) {
	want := DMJob{
		JobID: "update:42", UpdateID: 42, ChatID: 42424242, MessageID: 9,
		Source: DMSourceOwnerPrivateChat, SenderUserID: 42424242,
		MessageThreadID: 8, FileID: "file", FileUniqueID: "unique", MIMEType: "image/jpeg",
		MediaGroupID: "album", Attempts: 2,
	}
	raw, err := encodeDMJob(want)
	if err != nil {
		t.Fatal(err)
	}
	got, err := decodeDMJob(raw)
	if err != nil {
		t.Fatal(err)
	}
	got.raw = ""
	if !reflect.DeepEqual(*got, want) {
		t.Fatalf("round trip mismatch:\n got: %#v\nwant: %#v", *got, want)
	}
}

func TestPublicPostDMJobRoundTrip(t *testing.T) {
	want := DMJob{
		JobID: "message:-2001:77", UpdateID: 43, ChatID: -2001, MessageID: 77,
		Source: DMSourceChannelDirectMessages, TopicID: 12,
		PublicPostUsername: "example_channel", PublicPostMessageID: 12345,
		Attempts: 1,
	}
	raw, err := encodeDMJob(want)
	if err != nil {
		t.Fatal(err)
	}
	got, err := decodeDMJob(raw)
	if err != nil {
		t.Fatal(err)
	}
	got.raw = ""
	if !reflect.DeepEqual(*got, want) {
		t.Fatalf("round trip mismatch:\n got: %#v\nwant: %#v", *got, want)
	}
}

func TestNormalizeDMJobDerivesStableID(t *testing.T) {
	job, err := normalizeDMJob(DMJob{UpdateID: 123, FileID: "file"})
	if err != nil {
		t.Fatal(err)
	}
	if job.JobID != "update:123" {
		t.Fatalf("derived ID = %q, want update:123", job.JobID)
	}

	job, err = normalizeDMJob(DMJob{ChatID: -1001, MessageID: 55, FileID: "file"})
	if err != nil {
		t.Fatal(err)
	}
	if job.JobID != "message:-1001:55" {
		t.Fatalf("derived ID = %q, want message:-1001:55", job.JobID)
	}
}

func TestNormalizeDMJobRequiresExactlyOneCompleteInput(t *testing.T) {
	valid := []DMJob{
		{UpdateID: 1, FileID: "file"},
		{UpdateID: 2, PublicPostUsername: "example_channel", PublicPostMessageID: 42},
	}
	for _, job := range valid {
		if _, err := normalizeDMJob(job); err != nil {
			t.Fatalf("valid job %#v rejected: %v", job, err)
		}
	}
	invalid := []DMJob{
		{UpdateID: 3},
		{UpdateID: 4, FileID: "file", PublicPostUsername: "example_channel", PublicPostMessageID: 42},
		{UpdateID: 5, PublicPostUsername: "example_channel"},
		{UpdateID: 6, PublicPostMessageID: 42},
		{UpdateID: 7, PublicPostUsername: "example_channel", PublicPostMessageID: -1},
	}
	for _, job := range invalid {
		if got, err := normalizeDMJob(job); err == nil {
			t.Fatalf("invalid job %#v normalized to %#v", job, got)
		}
	}
}

func TestDecodeDMJobRejectsMismatchedEnvelopeID(t *testing.T) {
	_, err := decodeDMJob(`{"key":"one","job":{"job_id":"two"}}`)
	if err == nil {
		t.Fatal("expected mismatched envelope ID to fail")
	}
}

func TestRetryPreservesStrictFIFO(t *testing.T) {
	// The consumer removes from the right with BRPOPLPUSH. A retry therefore
	// has to append to that same (oldest) end to be consumed before jobs that
	// were queued after it.
	if !strings.Contains(retryDMScriptSource, "redis.call('RPUSH', KEYS[2], ARGV[2])") {
		t.Fatal("retry script does not put the failed job at the next-consumed end")
	}
}
