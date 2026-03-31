#!/bin/sh
# Creates one database and one user per service, all named payment_<service>.
# It is safe to run again, which also sets the passwords again. It changes
# nothing that has another name.
set -eu

container=${DATABASE_CONTAINER:-payment-platform-postgres-1}
superuser=${DATABASE_SUPERUSER:-postgres}

for service in gateway webhook payment provider notification; do
	var=$(echo "$service" | tr a-z A-Z)_DB_PASSWORD
	eval "password=\${$var:-}"
	# It is also part of a URL, so only letters and digits.
	case $password in
	'' | *[!A-Za-z0-9]*) echo "$var is empty or has other characters than letters and digits" >&2; exit 1 ;;
	esac
	# The password goes through stdin, because arguments show up in ps.
	docker exec -i "$container" psql -qX -v ON_ERROR_STOP=1 -U "$superuser" -d postgres <<SQL
\\set name payment_$service
\\set password $password
-- Only for this session: keep the password out of the server log.
SET log_statement = 'none';
SET log_min_duration_statement = -1;
SET log_min_error_statement = 'panic';
SELECT format('CREATE ROLE %I', :'name')
WHERE NOT EXISTS (SELECT FROM pg_roles WHERE rolname = :'name') \\gexec
ALTER ROLE :"name" LOGIN NOSUPERUSER NOCREATEDB NOCREATEROLE NOREPLICATION NOBYPASSRLS
	CONNECTION LIMIT 10 PASSWORD :'password';
SELECT format('CREATE DATABASE %I OWNER %I', :'name', :'name')
WHERE NOT EXISTS (SELECT FROM pg_database WHERE datname = :'name') \\gexec
-- Postgres lets every user connect to a new database.
REVOKE ALL ON DATABASE :"name" FROM PUBLIC;
SQL
	echo "payment_$service is ready"
done
