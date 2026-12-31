package main

func isASCIIAlphaNum(c byte) bool {
	return (c >= 'a' && c <= 'z') || (c >= 'A' && c <= 'Z') || (c >= '0' && c <= '9')
}

func isIdentifierByte(c byte) bool {
	return isASCIIAlphaNum(c) || c == '_' || c == '-' || c == '.'
}

func validateIdentifier64(s string) bool {
	if len(s) == 0 || len(s) > 64 {
		return false
	}
	for i := range len(s) {
		if !isIdentifierByte(s[i]) {
			return false
		}
	}
	return true
}

func validateLobbyKey(key string) bool {
	return validateIdentifier64(key)
}

func validateMatchmakingTicket(ticket string) bool {
	return validateIdentifier64(ticket)
}

func validateMatchmakingQueue(queue string) bool {
	return validateIdentifier64(queue)
}

func validateMatchmakingTag(tag string) bool {
	if len(tag) < 4 || len(tag) > 8 {
		return false
	}
	for i := range len(tag) {
		c := tag[i]
		if !((c >= 'A' && c <= 'Z') || (c >= '0' && c <= '9')) {
			return false
		}
	}
	return true
}

func validateVersion(version string) bool {
	if len(version) == 0 || len(version) > 32 || !isASCIIAlphaNum(version[0]) {
		return false
	}
	for i := 1; i < len(version); i++ {
		if !isIdentifierByte(version[i]) {
			return false
		}
	}
	return true
}

func validatePort(port int) bool {
	return port >= 0 && port <= 65535
}

// validatePeerPort excludes the deployment-only ephemeral listener port. A
// coordination response must always advertise a usable remote endpoint.
func validatePeerPort(port int) bool {
	return port >= 1 && port <= 65535
}
