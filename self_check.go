package main

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"slices"
	"strings"
	"time"
)

const (
	selfCheckTimeout        = time.Minute
	selfCheckRequestTimeout = 10 * time.Second
	// Real players have another version, so the server never matches them with
	// the players of a check.
	selfCheckVersion = "0.0.0-check"
)

// selfCheckPorts tell the two made-up players of a check apart.
var selfCheckPorts = [2]int{45871, 45872}

// checkServer hosts a lobby and makes a Quick Play and a Match by Code match on
// a running server, the way two players' games would.
func checkServer(ctx context.Context, address string, config Config) error {
	base, err := url.Parse(address)
	if err != nil || (base.Scheme != "http" && base.Scheme != "https") || base.Host == "" ||
		strings.Trim(base.Path, "/") != "" || base.RawQuery != "" || base.User != nil {
		return errors.New("-check needs the address of a server, such as http://127.0.0.1:8080")
	}
	ctx, cancel := context.WithTimeout(ctx, selfCheckTimeout)
	defer cancel()
	check := &selfCheck{
		address:  base.Scheme + "://" + base.Host + apiPrefix,
		identity: clientIdentity{ClientVersion: selfCheckVersion, CompatibilityID: config.Service.CompatibilityID},
	}
	if err := check.lobby(ctx); err != nil {
		return fmt.Errorf("lobby: %w", err)
	}
	registration := func() matchmakingCancelRequest {
		return matchmakingCancelRequest{Queue: "default", RegistrationToken: rand.Text()}
	}
	if err := check.match(ctx, registration(), registration()); err != nil {
		return fmt.Errorf("Quick Play: %w", err)
	}
	a, b := rand.Text()[:8], rand.Text()[:8]
	code := func(self, peer string) matchmakingCancelRequest {
		return matchmakingCancelRequest{Queue: "code", MatchCode: &matchmakingTagPair{Self: self, Peer: peer}}
	}
	if err := check.match(ctx, code(a, b), code(b, a)); err != nil {
		return fmt.Errorf("Match by Code: %w", err)
	}
	return nil
}

type selfCheck struct {
	address  string
	identity clientIdentity
}

// send decodes a successful answer into response, which may be nil.
func (c *selfCheck) send(ctx context.Context, method, path, token string, body, response any) error {
	encoded, err := json.Marshal(body)
	if err != nil {
		return err
	}
	ctx, cancel := context.WithTimeout(ctx, selfCheckRequestTimeout)
	defer cancel()
	request, err := http.NewRequestWithContext(ctx, method, c.address+path, bytes.NewReader(encoded))
	if err != nil {
		return err
	}
	request.Header.Set("Content-Type", "application/json")
	// Behind -trust-proxy a direct local caller has to say who it is, as the
	// proxy does. A public proxy replaces this.
	request.Header.Set("X-Real-IP", "127.0.0.1")
	if token != "" {
		request.Header.Set("Authorization", "Bearer "+token)
	}
	answer, err := http.DefaultClient.Do(request)
	if err != nil {
		return err
	}
	defer answer.Body.Close()
	content, err := io.ReadAll(io.LimitReader(answer.Body, 1<<20))
	if err != nil {
		return err
	}
	if answer.StatusCode < 200 || answer.StatusCode > 299 {
		return fmt.Errorf("%s answered %d: %.200s", method, answer.StatusCode, strings.TrimSpace(string(content)))
	}
	if response == nil {
		return nil
	}
	return json.Unmarshal(content, response)
}

// selfCheckLobbyRequest is what a game sends to join or leave a lobby.
type selfCheckLobbyRequest struct {
	clientIdentity
	Port int `json:"port"`
}

func (c *selfCheck) lobby(ctx context.Context) (err error) {
	path := "/lobbies/check-" + rand.Text()
	var last lobbyResponse
	for _, port := range selfCheckPorts {
		request := selfCheckLobbyRequest{c.identity, port}
		var joined lobbyResponse
		if err := c.send(ctx, http.MethodPut, path, "", request, &joined); err != nil {
			return err
		}
		defer func() {
			err = errors.Join(err, c.send(context.WithoutCancel(ctx), http.MethodDelete, path, joined.Token, request, nil))
		}()
		last = joined
	}
	var ports []int
	if last.Lobby != nil {
		for _, member := range last.Lobby.Members {
			for _, endpoint := range member.Endpoints {
				ports = append(ports, endpoint.Port)
			}
		}
	}
	slices.Sort(ports)
	if !slices.Equal(ports, selfCheckPorts[:]) {
		return fmt.Errorf("it holds the ports %v, not both players", ports)
	}
	return nil
}

// match has two players look for each other. A claim is what identifies a
// player's search, both to make it and to cancel it.
func (c *selfCheck) match(ctx context.Context, claims ...matchmakingCancelRequest) (err error) {
	// Concurrent probes must each match their own two players.
	peerVersion := "check-" + rand.Text()
	type player struct {
		path, token string
		claim       matchmakingCancelRequest
	}
	players := make([]player, len(claims))
	for i, claim := range claims {
		claim.clientIdentity = c.identity
		players[i] = player{path: "/matchmaking/check-" + rand.Text(), claim: claim}
	}
	defer func() {
		for _, player := range players {
			if player.token != "" {
				err = errors.Join(err, c.send(context.WithoutCancel(ctx), http.MethodDelete, player.path, player.token, player.claim, nil))
			}
		}
	}()
	search := func(i int) (response matchmakingResponse, err error) {
		claim := players[i].claim
		err = c.send(ctx, http.MethodPut, players[i].path, players[i].token, matchmakingRequest{
			clientIdentity: claim.clientIdentity, PeerVersion: peerVersion, Queue: claim.Queue, Port: selfCheckPorts[i],
			Metadata: matchmakingMetadata{Character: "Carbon"}, MatchCode: claim.MatchCode,
			RegistrationToken: claim.RegistrationToken,
		}, &response)
		if err == nil {
			players[i].token = response.Token
		}
		return response, err
	}
	// The first player waits, the second one completes the match, and the first
	// one learns of it.
	early, err := search(0)
	if err != nil {
		return err
	}
	if early.Status != "waiting" || early.Match != nil {
		return fmt.Errorf("the first player should be waiting, got %s", early.Status)
	}
	second, err := search(1)
	if err != nil {
		return err
	}
	first, err := search(0)
	if err != nil {
		return err
	}
	if first.Status != "matched" || second.Status != "matched" || first.Match == nil || second.Match == nil {
		return fmt.Errorf("two players were %s and %s", first.Status, second.Status)
	}
	if first.Match.ID != second.Match.ID {
		return errors.New("the players got different matches")
	}
	if roles := first.Match.Role + " and " + second.Match.Role; roles != "host and client" && roles != "client and host" {
		return fmt.Errorf("the players became %s", roles)
	}
	for i, response := range []matchmakingResponse{second, first} {
		if peers := response.Match.Peer.Endpoints; len(peers) == 0 || peers[0].Port != selfCheckPorts[i] {
			return fmt.Errorf("a player got the wrong address %v", peers)
		}
	}
	return nil
}
