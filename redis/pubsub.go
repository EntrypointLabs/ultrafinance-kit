package redis

import (
	"context"
	"errors"
	"fmt"
	"sync"

	goredis "github.com/redis/go-redis/v9"
)

// SubscribeRaw starts listening on channels and hands back the library's own subscription object.
func (c *Client) SubscribeRaw(ctx context.Context, channels ...string) *goredis.PubSub {
	return c.rdb.Subscribe(ctx, channels...)
}

// Subscribe listens on a channel and returns its messages plus a function that stops listening.
func (c *Client) Subscribe(ctx context.Context, channel string) (<-chan []byte, func() error, error) {
	sub := c.rdb.Subscribe(ctx, channel)
	if _, err := sub.Receive(ctx); err != nil {
		return nil, nil, errors.Join(fmt.Errorf("redis: subscribe %s: %w", channel, err), sub.Close())
	}
	quit := make(chan struct{})
	stop := sync.OnceValue(func() error {
		close(quit)
		return sub.Close()
	})
	messages := sub.Channel()
	out := make(chan []byte)
	go func() {
		defer close(out)
		for {
			select {
			case msg, ok := <-messages:
				if !ok {
					return
				}
				select {
				case out <- []byte(msg.Payload):
				case <-quit:
					return
				case <-ctx.Done():
					_ = stop()
					return
				}
			case <-quit:
				return
			case <-ctx.Done():
				_ = stop()
				return
			}
		}
	}()
	return out, stop, nil
}
