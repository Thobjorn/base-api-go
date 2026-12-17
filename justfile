[group('migrate')]
migrate-up path count database:
	migrate -path {{path}} -database {{database}} up

[group('migrate')]
migrate-down path count database:
	migrate -path {{path}} -database {{database}} down {{count}}

