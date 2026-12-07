// Checks that a payload that cannot be turned into JSON is refused before anything is written.

package outbox

import (
	"context"
	"testing"

	"github.com/stretchr/testify/require"
)

// TestEnqueueRefusesBadPayload checks that an unencodable payload fails without touching the database.
func TestEnqueueRefusesBadPayload(t *testing.T) {
	err := Enqueue(context.Background(), nil, 1, "topic", "key", make(chan int))
	require.ErrorContains(t, err, "encode")
}
