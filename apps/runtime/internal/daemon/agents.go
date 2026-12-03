package daemon

import (
	"fmt"
	"os"
	"sort"

	"github.com/ascii-computer/teletype/apps/runtime/internal/config"
	"github.com/ascii-computer/teletype/apps/runtime/internal/llm"
)

// builtinProviders are available without configuration. Credentials come from the
// environment when a request is made, so listing a provider costs nothing.
var builtinProviders = map[string]config.Provider{
	"anthropic":  {Type: "anthropic"},
	"openai":     {Type: "openai", BaseURL: "https://api.openai.com/v1", APIKeyEnv: "OPENAI_API_KEY"},
	"openrouter": {Type: "openai", BaseURL: "https://openrouter.ai/api/v1", APIKeyEnv: "OPENROUTER_API_KEY"},
	"ollama":     {Type: "openai", BaseURL: "http://127.0.0.1:11434/v1"},
	"lmstudio":   {Type: "openai", BaseURL: "http://127.0.0.1:1234/v1"},
}

// DefaultModel is used when the config doesn't name one.
const DefaultModel = "anthropic:" + llm.DefaultAnthropicModel

// providerRegistry builds the model providers from the built-ins and the config.
func providerRegistry(cfg *config.Config) (*llm.Registry, error) {
	all := map[string]config.Provider{}
	for name, p := range builtinProviders {
		all[name] = p
	}
	for name, p := range cfg.Providers {
		all[name] = p
	}
	names := make([]string, 0, len(all))
	for name := range all {
		names = append(names, name)
	}
	sort.Strings(names)
	reg := llm.NewRegistry()
	for _, name := range names {
		p := all[name]
		key := ""
		if p.APIKeyEnv != "" {
			key = os.Getenv(p.APIKeyEnv)
		}
		switch p.Type {
		case "anthropic":
			reg.Add(llm.NewAnthropic(llm.AnthropicConfig{Name: name, APIKey: key, BaseURL: p.BaseURL}))
		case "openai":
			if p.BaseURL == "" {
				return nil, fmt.Errorf("provider %q: base_url is required", name)
			}
			reg.Add(llm.NewOpenAI(llm.OpenAIConfig{Name: name, BaseURL: p.BaseURL, APIKey: key}))
		default:
			return nil, fmt.Errorf("provider %q: unknown type %q (want anthropic or openai)", name, p.Type)
		}
	}
	return reg, nil
}
