package secrets

import (
	"slices"
	"testing"
)

func TestValuesSkipsTrivialWords(t *testing.T) {
	got := Values(FormatDotenv, []byte("A=false\nB=TRUE\nC=null\nD=None\nE=s3cr3t-token\nF=falsehood\n"))
	want := []string{"s3cr3t-token", "falsehood"}
	if !slices.Equal(got, want) {
		t.Fatalf("Values = %q, want %q", got, want)
	}
}
