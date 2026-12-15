//go:build !linux

package engine

import "context"

func DataOwner() string                                        { return "" }
func (c *Client) EnsureReadableData(ctx context.Context) error { return nil }
