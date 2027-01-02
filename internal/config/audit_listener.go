package config

import (
	"errors"
	"fmt"
	"reflect"

	"github.com/caarlos0/env/v11"
)

// AuditListener is the complete configuration of the audit listener. It
// shares the MESSAGING_* and LOG_* variables of the API, and knows nothing
// about its database nor its authentication.
type AuditListener struct {
	Env       string    `env:"APP_ENV" envDefault:"development"`
	Messaging Messaging `envPrefix:"MESSAGING_"`
	Bucket    Bucket    `envPrefix:"AUDIT_BUCKET_"`
	Log       Log       `envPrefix:"LOG_"`
}

// Bucket groups the settings of an S3-compatible bucket.
type Bucket struct {
	// Endpoint is the URL of the S3 service, e.g. https://s3.fr-par.scw.cloud
	Endpoint string `env:"ENDPOINT,required,notEmpty"`
	Region   string `env:"REGION,required,notEmpty"`
	Name     string `env:"NAME,required,notEmpty"`
	// PathStyle puts the bucket name in the path instead of the host name:
	// needed by most self-hosted servers.
	PathStyle       bool   `env:"PATH_STYLE" envDefault:"false"`
	AccessKeyID     string `env:"ACCESS_KEY_ID,required,notEmpty,unset"`
	SecretAccessKey string `env:"SECRET_ACCESS_KEY,required,notEmpty,unset"`
}

// LoadAuditListener reads and validates the configuration of the audit
// listener.
func LoadAuditListener() (AuditListener, error) {
	cfg, err := env.ParseAs[AuditListener]()
	if err != nil {
		return AuditListener{}, fmt.Errorf("config: %w", nameVariables(err, reflect.TypeFor[AuditListener]()))
	}
	if err := cfg.validate(); err != nil {
		return AuditListener{}, fmt.Errorf("config: %w", err)
	}
	return cfg, nil
}

// IsDevelopment reports whether the production rules are relaxed.
func (c AuditListener) IsDevelopment() bool { return c.Env == EnvDevelopment }

func (c AuditListener) validate() error {
	// Same rules as the API for the URLs, which depend on the environment.
	rules := Config{Env: c.Env}

	var errs []error
	if err := c.Log.check(); err != nil {
		errs = append(errs, err)
	}
	if !c.Messaging.Enabled() {
		errs = append(errs, errors.New("MESSAGING_URL is required: audit events are read from the message broker"))
	} else if err := rules.checkBrokerURL(c.Messaging.URL); err != nil {
		errs = append(errs, fmt.Errorf("MESSAGING_URL %w", err))
	}
	if err := rules.checkURL(c.Bucket.Endpoint); err != nil {
		errs = append(errs, fmt.Errorf("AUDIT_BUCKET_ENDPOINT %w", err))
	}
	return errors.Join(errs...)
}
