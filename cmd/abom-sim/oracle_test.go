package main

import (
	"context"
	"io"
	"strings"
	"testing"
)

// A negative --show is refused as the flag it is, before anything is read, rather than panicking as a
// slice bound once the report is printed.
func TestTheOracleRefusesANegativeShow(t *testing.T) {
	err := runOracle(context.Background(), []string{"--abom", "http://127.0.0.1:1", "--show=-1"}, io.Discard, io.Discard)
	if err == nil || !strings.Contains(err.Error(), "--show") {
		t.Errorf("oracle took --show=-1: %v", err)
	}
}
