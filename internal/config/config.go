package config

import (
	"fmt"
	"os"

	"github.com/ilyakaznacheev/cleanenv"
)

func NewAppConfig() (*AppConfig, error) {
	var cfg AppConfig
	if err := getConfig(&cfg); err != nil {
		return nil, err
	}
	return &cfg, nil
}

func NewSpeakerConfig() (*SpeakerConfig, error) {
	var cfg SpeakerConfig
	if err := getConfig(&cfg); err != nil {
		return nil, err
	}

	if err := cfg.check(); err != nil {
		return nil, err
	}
	return &cfg, nil
}

func getConfig(cfg any) error {
	if _, err := os.Stat(".env"); err == nil {
		if err := cleanenv.ReadConfig(".env", cfg); err != nil {
			return fmt.Errorf("failed to read .env file: %w", err)
		}
	} else {
		if err := cleanenv.ReadEnv(cfg); err != nil {
			return fmt.Errorf("failed to read environment variables: %w", err)
		}
	}
	return nil
}
