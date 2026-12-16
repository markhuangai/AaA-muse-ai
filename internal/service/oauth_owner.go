package service

import (
	"strings"

	"github.com/markhuangai/AaA-muse-ai/internal/config"
)

// Legacy direct keys may keep any configured name; OAuth must never
// expose or persist a name that contains a configured credential.
func unsafeOAuthOwner(cfg *config.Config, name string) bool {
	for _, credential := range cfg.Secrets() {
		if credential != "" && strings.Contains(name, credential) {
			return true
		}
	}
	return false
}
