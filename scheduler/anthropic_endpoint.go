//go:build !pyintegration

package main

func anthropicMessagesURL() (string, error) { return anthropicProductionURL, nil }
