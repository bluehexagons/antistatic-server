package main

// Gameplay columns follow the Antistatic-specific schema in antistatic_reports.go.
var adminGameplayTemplate = adminTemplate("admin/listing.gohtml", "admin/list.gohtml", "admin/antistatic_gameplay.gohtml")

func (r gameplayRecord) filterText() []string {
	connection := "offline"
	if r.Online {
		connection = "online"
	}
	return []string{r.AppVersion, r.Mode, connection, r.Stage, r.Character, r.OpponentCharacter, r.Result}
}
