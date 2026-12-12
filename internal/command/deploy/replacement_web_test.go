package deploy

import (
	"context"
	"encoding/json"
	"io"
	"sync"
	"testing"
	"time"

	"github.com/Khan/genqlient/graphql"
	"github.com/stretchr/testify/require"
	fly "github.com/superfly/fly-go"
	"github.com/superfly/fly-go/flaps"
	"github.com/superfly/flyctl/internal/mock"
)

type replacementClaims struct {
	mu          sync.Mutex
	winners     map[string]string
	loseReply   bool
	unsupported bool
}

func replacementWebClient() *mock.Client {
	c := &replacementClaims{winners: map[string]string{}}
	return &mock.Client{GenqClientFunc: func() graphql.Client { return c }}
}

func (c *replacementClaims) MakeRequest(_ context.Context, req *graphql.Request, resp *graphql.Response) error {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.unsupported {
		return nil // No decision field in the response.
	}
	input := req.Variables.(map[string]any)["input"].(map[string]any)
	key := input["appId"].(string) + "/" + input["originalId"].(string)
	if id, ok := input["successorId"].(string); ok && c.winners[key] == "" {
		c.winners[key] = id
		if c.loseReply {
			c.loseReply = false

			return io.ErrUnexpectedEOF
		}
	}
	data, err := json.Marshal(map[string]any{"claimMachineReplacement": map[string]string{"winner": c.winners[key]}})
	if err != nil {
		return err
	}

	return json.Unmarshal(data, resp.Data)
}

func TestReplacementLostClaimReply(t *testing.T) {
	web := replacementWebClient()
	web.GenqClient().(*replacementClaims).loseReply = true
	md := &machineDeployment{apiClient: web, app: &flaps.App{Name: "test"}}
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	require.NoError(t, md.checkWinner(ctx, "old", "winner"))
	require.ErrorContains(t, md.checkWinner(ctx, "old", "other"), "already replaced by winner")
}

func TestCreateFirstRequiresWebBeforeLaunch(t *testing.T) {
	web := replacementWebClient()
	web.GenqClient().(*replacementClaims).unsupported = true
	md := &machineDeployment{apiClient: web, app: &flaps.App{Name: "test"}}
	// No Flaps client is installed. Any Machine operation fails this test.
	_, err := md.replaceMachineCreateFirst(t.Context(), "old", nil, fly.LaunchMachineInput{Config: &fly.MachineConfig{}})
	require.ErrorContains(t, err, "no replacement decision")
}
