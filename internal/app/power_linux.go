package app

import (
	"os"
	"path/filepath"
	"strings"
)

// onACPower is false only when there is a mains supply and none is online.
func onACPower() bool {
	supplies, _ := filepath.Glob("/sys/class/power_supply/*")
	mains := false
	for _, s := range supplies {
		kind, _ := os.ReadFile(filepath.Join(s, "type"))
		if strings.TrimSpace(string(kind)) != "Mains" {
			continue
		}
		mains = true
		if online, _ := os.ReadFile(filepath.Join(s, "online")); strings.TrimSpace(string(online)) == "1" {
			return true
		}
	}
	return !mains
}
