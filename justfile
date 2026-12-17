[group('migrate')]
migrate-up path database:
	migrate -path {{path}} -database {{database}} up

[group('migrate')]
migrate-down path count database:
	migrate -path {{path}} -database {{database}} down

[group('migrate')]
migrate-create ext dir name:
	migrate create -ext {{ext}} -dir {{dir}} -format 20060102150405 -tz UTC {{name}}

