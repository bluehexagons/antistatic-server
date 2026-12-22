package main

import (
	"os"
	"regexp"
	"strings"
	"testing"
)

func TestNoticesCoverEveryModule(t *testing.T) {
	raw, err := os.ReadFile("go.mod")
	if err != nil {
		t.Fatal(err)
	}
	modules := regexp.MustCompile(`(?m)^(?:require)?\s+(\S+) v\d`).FindAllStringSubmatch(string(raw), -1)
	if len(modules) == 0 {
		t.Fatal("found no required modules in go.mod")
	}
	for _, module := range modules {
		if !strings.Contains(thirdPartyNotices, "  "+module[1]+"\n") {
			t.Errorf("THIRD_PARTY_NOTICES.txt does not list %s; add it, with its license if that differs", module[1])
		}
	}
	if !strings.Contains(licenseText, "Apache License") || !strings.Contains(thirdPartyNotices, "Copyright 2009 The Go Authors") {
		t.Error("the embedded licenses are incomplete")
	}
}
