//go:build !pyintegration

package main

import "time"

func anthropicEntryTimeout() time.Duration { return anthropicCallTimeout }

func anthropicMessagesURL() (string, error) { return anthropicProductionURL, nil }
