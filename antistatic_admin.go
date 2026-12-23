package main

import "strconv"

// Gameplay columns and fields follow the Antistatic-specific schema in
// antistatic_reports.go.
var adminGameplay = adminCollection[gameplayRecord]{
	collection: gameplayCollection, name: "Gameplay samples", shortName: "Gameplay",
	fields: []adminField[gameplayRecord]{
		{Key: "mode", Name: "Mode", Value: func(r gameplayRecord) string { return r.Mode }},
		{Key: "connection", Name: "Connection", Value: func(r gameplayRecord) string {
			if r.Online {
				return "online"
			}
			return "offline"
		}},
		{Key: "stage", Name: "Stage", Value: func(r gameplayRecord) string { return r.Stage }},
		{Key: "character", Name: "Character", Value: func(r gameplayRecord) string { return r.Character }},
		{Key: "opponent", Name: "Opponent", Value: func(r gameplayRecord) string { return r.OpponentCharacter }},
		{Key: "result", Name: "Result", Value: func(r gameplayRecord) string { return r.Result }, unmeasured: true},
	},
	measure: adminMeasure[gameplayRecord]{
		Name: "Won", Label: "Won",
		value: func(r gameplayRecord) (float64, bool) {
			switch r.Result {
			case "win":
				return 1, true
			case "loss", "draw":
				return 0, true
			}
			return 0, false // Nobody won a match that was left.
		},
		sumUp: func(results []float64) string {
			var wins float64
			for _, won := range results {
				wins += won
			}
			return strconv.FormatFloat(100*wins/float64(len(results)), 'f', 0, 64) + "%"
		},
	},
	list: adminTemplate("admin/listing.gohtml", "admin/list.gohtml", "admin/antistatic_gameplay.gohtml"),
}
