package cjobs

import (
	"github.com/gocopper/copper/cconfig"
	"github.com/gocopper/copper/cerrors"
)

const defaultMaxConcurrency = 4

// Config configures the jobs package. It is read from the [cjobs] table of the app's config.
type Config struct {
	// MaxConcurrency is how many jobs one copy of the app runs at once. It is 4 by default.
	MaxConcurrency int `toml:"max_concurrency"`
}

// LoadConfig loads the jobs config from the app config
func LoadConfig(loader cconfig.Loader) (Config, error) {
	config := Config{
		MaxConcurrency: defaultMaxConcurrency,
	}

	err := loader.Load("cjobs", &config)
	if err != nil {
		return Config{}, cerrors.New(err, "failed to load cjobs config", nil)
	}

	if config.MaxConcurrency < 1 {
		return Config{}, cerrors.New(nil, "cjobs.max_concurrency must be at least 1", map[string]any{
			"max_concurrency": config.MaxConcurrency,
		})
	}

	return config, nil
}
