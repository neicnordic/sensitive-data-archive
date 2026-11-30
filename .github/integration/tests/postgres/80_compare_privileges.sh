#!/bin/sh
set -eou pipefail

## A grant that is added to initdb.d/04_grants.sql only reaches a new database,
## so compare the privileges of the migrated database with the fresh one.
## privileges_known_differences.txt lists the differences that exist today.
## Any other difference fails the test: fix it, or add it to that file with the reason.
cd "$(dirname "$0")"
export LC_ALL=C

dump() {
    psql -U postgres -h "$1" -d sda -At -F ' ' -v ON_ERROR_STOP=1 -f privileges.sql | sort
}
dump postgres >/tmp/privileges_fresh
dump migrate >/tmp/privileges_migrated

{
    comm -23 /tmp/privileges_fresh /tmp/privileges_migrated | sed 's/^/fresh only: /'
    comm -13 /tmp/privileges_fresh /tmp/privileges_migrated | sed 's/^/migrated only: /'
} >/tmp/privileges_differences

if ! sed '/^#/d' privileges_known_differences.txt | diff - /tmp/privileges_differences; then
    echo "The privileges of the migrated and the fresh database differ in a new way."
    echo "Lines with '>' are new differences, lines with '<' are known ones that are gone."
    exit 1
fi

echo "80_compare_privileges completed successfully"
