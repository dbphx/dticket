package platform

import (
	"fmt"

	"github.com/redis/go-redis/v9"
)

// NewRedis builds a client from a redis:// URL (no connection is made yet).
func NewRedis(url string) (*redis.Client, error) {
	opt, err := redis.ParseURL(url)
	if err != nil {
		return nil, fmt.Errorf("parse redis url: %w", err)
	}
	return redis.NewClient(opt), nil
}
