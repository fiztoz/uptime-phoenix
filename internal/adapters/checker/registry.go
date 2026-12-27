// Package checker implements the ports.Checker interface for all monitor types.
// Each type is one file. This file is the auto-registration registry.
package checker

import (
	"github.com/fiztoz/uptime-phoenix/internal/core/domain"
	"github.com/fiztoz/uptime-phoenix/internal/core/ports"
)

var registry = map[string]ports.Checker{}

// Register adds a checker to the registry. Called by each checker's init().
func Register(c ports.Checker) {
	registry[c.Type()] = c
}

// Get retrieves a checker by type string. Returns false if not found.
func Get(t string) (ports.Checker, bool) {
	c, ok := registry[t]
	return c, ok
}

// ValidateConfig checks a monitor config with the checker for its type. It is
// the one config check every way of creating or changing a monitor uses,
// including plans prepared by enrolled MCP keys. An unknown type is a
// validation error.
func ValidateConfig(monitorType string, config map[string]any) error {
	if config == nil {
		config = make(map[string]any)
	}
	c, ok := Get(monitorType)
	if !ok {
		return domain.ErrValidation
	}
	if err := c.Validate(config); err != nil {
		return err
	}
	if stricter, ok := c.(interface {
		ValidateNew(config map[string]any) error
	}); ok {
		return stricter.ValidateNew(config)
	}
	return nil
}
