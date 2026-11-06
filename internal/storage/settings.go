package storage

import (
	"context"
	"pellets/internal/domain"
	"strconv"
)

// Settings are database-wide presentation preferences, separate from queue
// selection. Each key is written independently.
type Settings map[string]string

type SettingsReader interface {
	ReadSettings(context.Context) (Settings, error)
}
type SettingsWriter interface {
	SaveSetting(context.Context, string, string, bool) error
}

func ValidateSetting(key, value string) error {
	valid := false
	switch key {
	case "theme":
		switch value {
		case "gruvbox-light", "gruvbox-dark", "light", "dark", "icy":
			valid = true
		}
	case "navigation_visible":
		valid = value == "true" || value == "false"
	case "navigation_width":
		width, err := strconv.Atoi(value)
		valid = err == nil && width >= 140 && width <= 360
	}
	if !valid {
		return domain.NewError(domain.Usage, "invalid_setting", "Choose a supported presentation setting and value.", nil)
	}
	return nil
}
