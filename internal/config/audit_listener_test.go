package config_test

import (
	"os"
	"strings"
	"testing"

	"api/internal/config"
)

// listener sets the minimal environment of the audit listener in production,
// without any variable of the API it does not need.
func listener(t *testing.T) {
	t.Helper()
	production(t)
	for _, name := range required {
		unset(t, name)
	}
	for name, value := range map[string]string{
		"AUDIT_BUCKET_ENDPOINT":          "https://s3.example.com",
		"AUDIT_BUCKET_REGION":            "fr-par",
		"AUDIT_BUCKET_NAME":              "audit",
		"AUDIT_BUCKET_ACCESS_KEY_ID":     "bucket-access-key",
		"AUDIT_BUCKET_SECRET_ACCESS_KEY": "bucket-secret-key",
	} {
		t.Setenv(name, value)
	}
}

func mustFailListener(t *testing.T, names ...string) string {
	t.Helper()
	_, err := config.LoadAuditListener()
	if err == nil {
		t.Fatalf("LoadAuditListener succeeded, want an error about %v", names)
	}
	for _, name := range names {
		if !strings.Contains(err.Error(), name) {
			t.Errorf("error %q does not name %s", err, name)
		}
	}
	return err.Error()
}

func TestAuditListenerNeedsNeitherDatabaseNorAuthentication(t *testing.T) {
	listener(t)

	cfg, err := config.LoadAuditListener()
	if err != nil {
		t.Fatalf("LoadAuditListener: %v", err)
	}

	if cfg.IsDevelopment() || cfg.Messaging.Exchange != "events" || cfg.Bucket.Name != "audit" || cfg.Bucket.PathStyle {
		t.Errorf("configuration = %+v, want the production one with its defaults", cfg)
	}
}

func TestAuditListenerRequiresABrokerAndABucket(t *testing.T) {
	for _, name := range []string{
		"MESSAGING_URL",
		"AUDIT_BUCKET_ENDPOINT",
		"AUDIT_BUCKET_REGION",
		"AUDIT_BUCKET_NAME",
		"AUDIT_BUCKET_ACCESS_KEY_ID",
		"AUDIT_BUCKET_SECRET_ACCESS_KEY",
	} {
		t.Run(name, func(t *testing.T) {
			listener(t)
			unset(t, name)

			mustFailListener(t, name)
		})
	}
}

// plainConnections points the listener at a broker and a bucket without TLS.
func plainConnections(t *testing.T) {
	t.Helper()
	listener(t)
	t.Setenv("MESSAGING_URL", "amqp://api:broker-password@broker.internal:5672/api")
	t.Setenv("AUDIT_BUCKET_ENDPOINT", "http://s3.example.com")
}

func TestAuditListenerConnectionsMustBeEncryptedInProduction(t *testing.T) {
	plainConnections(t)

	msg := mustFailListener(t, "MESSAGING_URL", "AUDIT_BUCKET_ENDPOINT")
	if strings.Contains(msg, "broker-password") {
		t.Errorf("error %q reveals the broker password", msg)
	}
}

func TestAuditListenerAcceptsPlainConnectionsInDevelopment(t *testing.T) {
	plainConnections(t)
	t.Setenv("APP_ENV", "development")

	if _, err := config.LoadAuditListener(); err != nil {
		t.Errorf("LoadAuditListener: %v", err)
	}
}

func TestAuditListenerSecretsAreRemovedFromTheEnvironmentOnceLoaded(t *testing.T) {
	listener(t)

	if _, err := config.LoadAuditListener(); err != nil {
		t.Fatal(err)
	}

	for _, name := range []string{"MESSAGING_URL", "AUDIT_BUCKET_ACCESS_KEY_ID", "AUDIT_BUCKET_SECRET_ACCESS_KEY"} {
		if _, set := os.LookupEnv(name); set {
			t.Errorf("%s is still in the environment", name)
		}
	}
}
