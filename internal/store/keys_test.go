package store

import (
	"reflect"
	"strings"
	"testing"
)

func TestKeyspaceIsVersionedAndChannelScoped(t *testing.T) {
	keys := newKeyspace(-1001234567890)
	wantPrefix := "teleboyankeeper:v1:{channel:-1001234567890}"
	if keys.prefix != wantPrefix {
		t.Fatalf("prefix = %q, want %q", keys.prefix, wantPrefix)
	}

	values := reflect.ValueOf(keys)
	typeInfo := values.Type()
	for i := 0; i < values.NumField(); i++ {
		name := typeInfo.Field(i).Name
		value := values.Field(i).String()
		if !strings.HasPrefix(value, wantPrefix) {
			t.Errorf("keyspace.%s = %q does not start with %q", name, value, wantPrefix)
		}
	}
}

func TestAllScriptKeysShareRedisClusterSlot(t *testing.T) {
	keys := newKeyspace(99)
	values := reflect.ValueOf(keys)
	for i := 0; i < values.NumField(); i++ {
		value := values.Field(i).String()
		if !strings.Contains(value, "{channel:99}") {
			t.Fatalf("key %q lacks the channel hash tag", value)
		}
	}
}
