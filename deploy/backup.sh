#!/bin/sh
# Database backups.
#   sh backup.sh once            one dump now
#   sh backup.sh loop            one dump a day at $BACKUP_HOUR (UTC), forever
#   sh backup.sh restore FILE    restore FILE into the database (asks first).
#                                Stop the API before and start it after: it
#                                caches database details that a restore changes.
# Connection comes from PGHOST, PGUSER, PGPASSWORD, PGDATABASE.
set -eu

DIR=${BACKUP_DIR:-/backups}
KEEP=${BACKUP_KEEP_DAYS:-14}

once() {
	mkdir -p "$DIR"
	file="$DIR/gapcore-$(date -u +%Y%m%d-%H%M%S).dump"
	# Custom format: compressed, and pg_restore can pick tables out of it.
	pg_dump --format=custom --no-owner --file="$file.tmp"
	mv "$file.tmp" "$file"
	echo "$(date -u +%FT%TZ) backup ok: $file ($(du -h "$file" | cut -f1))"
	find "$DIR" -name 'gapcore-*.dump' -mtime +"$KEEP" -print -delete
}

case "${1:-once}" in
once)
	once
	;;
loop)
	hour=${BACKUP_HOUR:-6}
	while true; do
		today=$(date -u +%Y%m%d)
		if [ "$(date -u +%H)" -eq "$hour" ] && [ ! -f "$DIR/.done-$today" ]; then
			if once; then
				rm -f "$DIR"/.done-*
				touch "$DIR/.done-$today"
			else
				echo "$(date -u +%FT%TZ) BACKUP FAILED" >&2
			fi
		fi
		sleep 300
	done
	;;
restore)
	file=${2:?usage: backup.sh restore FILE}
	echo "Stop the API first (docker compose stop api) and start it again afterwards."
	printf 'This replaces the data in %s with %s. Type "restore" to go on: ' "$PGDATABASE" "$file"
	read -r answer
	[ "$answer" = "restore" ] || { echo "cancelled"; exit 1; }
	pg_restore --clean --if-exists --no-owner --dbname="$PGDATABASE" "$file"
	echo "restored $file"
	;;
*)
	echo "usage: backup.sh once | loop | restore FILE" >&2
	exit 2
	;;
esac
