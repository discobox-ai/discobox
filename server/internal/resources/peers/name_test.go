package peers_test

import (
	"context"
	"errors"
	"net/http"
	"testing"

	apigen "github.com/discobox-ai/discobox/api/gen"
	apimodel "github.com/discobox-ai/discobox/api/model"
	"github.com/discobox-ai/discobox/server/internal/resources/peers"
)

func TestCreatePeerRefusesNameWithControlCharacters(t *testing.T) {
	svc := peers.NewService(newStore(t), nil)
	_, err := svc.CreatePeer(context.Background(), apimodel.CreatePeerBody{
		PeerId: displayID, Name: apigen.NewOptString("Bad\x1b[31mName"),
	})
	var status interface{ StatusCode() int }
	if !errors.As(err, &status) || status.StatusCode() != http.StatusBadRequest {
		t.Fatalf("create = %v, want a 400 refusing the name", err)
	}
}
