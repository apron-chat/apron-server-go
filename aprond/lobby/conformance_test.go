package lobby_test

import (
	"strings"
	"testing"

	"github.com/apron-chat/apron-server-go/apron/conformance"
	"github.com/apron-chat/apron-server-go/aprond/lobby"
)

// Lobby mode keeps the protocol's core: the checks, which run as guests,
// pass in the Lobby, a guest's default room.
func TestLobbyConformance(t *testing.T) {
	s := start(t, setup{mode: lobby.ModeLobby})
	conformance.Run(t, conformance.Config{URL: "ws" + strings.TrimPrefix(s.http.URL, "http") + "/ws"})
}
