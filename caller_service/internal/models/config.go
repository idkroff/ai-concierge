package models

import (
	"fmt"
	"os"
	"regexp"
	"strings"

	"concierge/internal/budget"
)

type AppConfig struct {
	Token    string
	Limits   budget.Limits
	APIKey   string
	Folder   string
	HTTPPort string
}

func LoadConfig() (*AppConfig, error) {
	token := os.Getenv("CALLER_AUTH_TOKEN")
	if len(token) < 32 || !regexp.MustCompile(`^[a-fA-F0-9]{32,128}$`).MatchString(os.Getenv("AMI_PASSWORD")) {
		return nil, fmt.Errorf("invalid CALLER_AUTH_TOKEN or AMI_PASSWORD")
	}
	limits, err := budget.FromEnv()
	if err != nil {
		return nil, err
	}

	apiKey := strings.TrimSpace(os.Getenv("API_KEY"))
	folder := strings.TrimSpace(os.Getenv("FOLDER"))
	httpPort := strings.TrimSpace(os.Getenv("HTTP_PORT"))

	if apiKey == "" || folder == "" {
		return nil, fmt.Errorf("API_KEY и FOLDER должны быть установлены")
	}

	if httpPort == "" {
		httpPort = "8080"
	}

	return &AppConfig{
		Token: token, Limits: limits, APIKey: apiKey,
		Folder:   folder,
		HTTPPort: httpPort,
	}, nil
}
