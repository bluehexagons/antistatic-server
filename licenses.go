package main

import _ "embed"

// A release asset is a bare binary, so it carries its own license and those of
// the code linked into it. -licenses prints them.
var (
	//go:embed LICENSE
	licenseText string
	//go:embed THIRD_PARTY_NOTICES.txt
	thirdPartyNotices string
)
