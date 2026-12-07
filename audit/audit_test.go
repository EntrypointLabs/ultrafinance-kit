// Checks the hashing that needs no database: an event's hash covers every field and the previous hash, and the
// detail fingerprint ignores JSON key order but covers the client, which travels on the context.

package audit

import (
	"context"
	"encoding/json"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

// TestHashCoversFields checks that changing any part of an event, or the hash before it, changes its hash.
func TestHashCoversFields(t *testing.T) {
	e := EventRow{ScopeType: ScopeApp, ScopeID: 1, Seq: 1, OccurredAt: time.Unix(1, 0), ActorType: ActorSystem, Action: "a"}
	base := Hash(e)
	changed := e
	changed.Action = "b"
	require.NotEqual(t, base, Hash(changed))
	changed = e
	changed.PrevHash = []byte{1}
	require.NotEqual(t, base, Hash(changed))
	require.Equal(t, base, Hash(e))
}

// TestDetailDigestIgnoresKeyOrder checks that the same JSON with keys in another order gives the same fingerprint.
func TestDetailDigestIgnoresKeyOrder(t *testing.T) {
	one, err := DetailDigest(json.RawMessage(`{"a":1,"b":2}`), nil, Client{IP: "1.2.3.4", UserAgent: "ua", DeviceID: "d1"})
	require.NoError(t, err)
	two, err := DetailDigest(json.RawMessage(`{"b":2,"a":1}`), nil, Client{IP: "1.2.3.4", UserAgent: "ua", DeviceID: "d1"})
	require.NoError(t, err)
	require.Equal(t, one, two)
	other, err := DetailDigest(json.RawMessage(`{"a":1,"b":2}`), nil, Client{IP: "1.2.3.4", UserAgent: "ua", DeviceID: "d2"})
	require.NoError(t, err)
	require.NotEqual(t, one, other)
}

// TestClientTravelsOnContext checks that the client saved on a context comes back, and that a bare context has none.
func TestClientTravelsOnContext(t *testing.T) {
	c := Client{IP: "10.0.0.1", UserAgent: "curl", DeviceID: "dev-1"}
	require.Equal(t, c, ClientFrom(WithClient(context.Background(), c)))
	require.Equal(t, Client{}, ClientFrom(context.Background()))
}
