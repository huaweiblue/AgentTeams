package main

import (
	"context"
	"encoding/json"
	"errors"
	"log/slog"
	"net/http"
	"os"
	"os/signal"
	"strconv"
	"strings"
	"syscall"
	"time"

	"github.com/agentscope-ai/AgentTeams/agentteams-controller/internal/knowledge/provisioner"
	"github.com/agentscope-ai/AgentTeams/agentteams-controller/internal/knowledge/weknora"
)

func main() {
	logger := slog.New(slog.NewJSONHandler(os.Stdout, &slog.HandlerOptions{Level: slog.LevelInfo}))
	slog.SetDefault(logger)

	weknoraBaseURL := strings.TrimSpace(os.Getenv("WEKNORA_BASE_URL"))
	weknoraAPIKey := strings.TrimSpace(os.Getenv("WEKNORA_API_KEY"))
	authToken := strings.TrimSpace(os.Getenv("AGENTTEAMS_KNOWLEDGE_PROVISIONER_TOKEN"))
	modelsFile := strings.TrimSpace(os.Getenv("WEKNORA_MODELS_FILE"))
	if modelsFile == "" {
		modelsFile = "/etc/agentteams/models.json"
	}
	if weknoraBaseURL == "" || weknoraAPIKey == "" {
		logger.Error("WEKNORA_BASE_URL and WEKNORA_API_KEY are required")
		os.Exit(1)
	}
	if authToken == "" {
		logger.Error("AGENTTEAMS_KNOWLEDGE_PROVISIONER_TOKEN is required")
		os.Exit(1)
	}
	rawModels, err := os.ReadFile(modelsFile)
	if err != nil {
		logger.Error("read models file", "path", modelsFile, "error", err)
		os.Exit(1)
	}
	var modelConfig weknora.ModelConfig
	if err := json.Unmarshal(rawModels, &modelConfig); err != nil {
		logger.Error("decode models file", "path", modelsFile, "error", err)
		os.Exit(1)
	}
	if err := validateModels(modelConfig); err != nil {
		logger.Error("invalid models file", "path", modelsFile, "error", err)
		os.Exit(1)
	}

	publicBaseURL := strings.TrimSpace(os.Getenv("WEKNORA_PUBLIC_BASE_URL"))
	if publicBaseURL == "" {
		publicBaseURL = weknoraBaseURL
	}
	cfg := provisioner.Config{
		TenantPrefix:      envOr("WEKNORA_TENANT_PREFIX", "agentteams-"),
		KnowledgeBaseName: envOr("WEKNORA_KB_NAME_SUFFIX", "knowledge"),
		EndpointPrefix:    envOr("WEKNORA_AGENT_ENDPOINT_PREFIX", "agentteams-"),
		PublicBaseURL:     publicBaseURL,
		Models:            modelConfig,
	}
	if raw := strings.TrimSpace(os.Getenv("WEKNORA_MCP_RATE_LIMIT")); raw != "" {
		n, err := strconv.Atoi(raw)
		if err != nil || n < 1 {
			logger.Error("invalid WEKNORA_MCP_RATE_LIMIT", "value", raw)
			os.Exit(1)
		}
		cfg.RateLimitPerMin = n
	}
	if raw := strings.TrimSpace(os.Getenv("WEKNORA_MCP_TOOLS")); raw != "" {
		for _, item := range strings.Split(raw, ",") {
			if item = strings.TrimSpace(item); item != "" {
				cfg.MCPTools = append(cfg.MCPTools, item)
			}
		}
	}

	listenAddr := envOr("KNOWLEDGE_PROVISIONER_LISTEN_ADDR", ":8090")
	wk := weknora.NewClient(weknoraBaseURL, weknoraAPIKey)
	svc := provisioner.NewService(cfg, wk, logger)
	handler := provisioner.NewHandler(svc, authToken)

	server := &http.Server{
		Addr:              listenAddr,
		Handler:           handler.Routes(),
		ReadHeaderTimeout: 10 * time.Second,
		ReadTimeout:       30 * time.Second,
		WriteTimeout:      3 * time.Minute,
		IdleTimeout:       2 * time.Minute,
	}
	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
	defer stop()
	go func() {
		<-ctx.Done()
		shutdownCtx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
		defer cancel()
		_ = server.Shutdown(shutdownCtx)
	}()

	logger.Info("knowledge provisioner listening",
		"addr", listenAddr,
		"weknoraBaseURL", weknoraBaseURL,
		"publicBaseURL", publicBaseURL,
		"tenantPrefix", cfg.TenantPrefix,
		"endpointPrefix", cfg.EndpointPrefix,
	)
	if err := server.ListenAndServe(); err != nil && !errors.Is(err, http.ErrServerClosed) {
		logger.Error("knowledge provisioner stopped", "error", err)
		os.Exit(1)
	}
}

func envOr(key, fallback string) string {
	if value := strings.TrimSpace(os.Getenv(key)); value != "" {
		return value
	}
	return fallback
}

func validateModels(cfg weknora.ModelConfig) error {
	if strings.TrimSpace(cfg.BaseURL) == "" {
		return errors.New("base_url is required")
	}
	for name, spec := range map[string]weknora.ModelSpec{
		"embedding": cfg.Embedding,
		"chat":      cfg.Chat,
		"rerank":    cfg.Rerank,
	} {
		if strings.TrimSpace(spec.Name) == "" || strings.TrimSpace(spec.Type) == "" || strings.TrimSpace(spec.APIKey) == "" {
			return errors.New(name + " model requires name, type and api_key")
		}
		if strings.TrimSpace(spec.Provider) == "" || strings.TrimSpace(spec.InterfaceType) == "" {
			return errors.New(name + " model requires provider and interface_type")
		}
	}
	return nil
}
