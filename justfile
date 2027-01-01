# golang-migrate CLI at the version pinned in go.mod (tool directive).
# The postgres build tag compiles in the PostgreSQL driver.
migrate := "go run -tags postgres github.com/golang-migrate/migrate/v4/cmd/migrate"

# Run the API and the audit listener together. Ctrl+C stops both.
[group('dev')]
[parallel]
dev: api audit-listener

# Run the API.
[group('dev')]
api:
	go run ./cmd/api

# Run the audit listener.
[group('dev')]
audit-listener:
	go run ./cmd/audit-listener

# Recipes start with @ so that just does not echo the command: the database
# URL contains the password and would end up in terminal and CI logs.

# Apply all pending migrations, or only the next N.
[group('migrate')]
migrate-up path database count="all":
	@{{migrate}} -path {{quote(path)}} -database {{quote(database)}} up {{ if count == "all" { "" } else { quote(count) } }}

# Roll back the last migration by default, the last N, or all of them.
[group('migrate')]
migrate-down path database count="1":
	@{{migrate}} -path {{quote(path)}} -database {{quote(database)}} down {{ if count == "all" { "-all" } else { quote(count) } }}

# Create a timestamped (UTC) pair of up/down migration files.
[group('migrate')]
migrate-create ext dir name:
	@{{migrate}} create -ext {{quote(ext)}} -dir {{quote(dir)}} -format 20060102150405 -tz UTC {{quote(name)}}

