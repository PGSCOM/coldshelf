#!/bin/sh
# Example hook: reads one JSON event on stdin and appends it to a log. Copy
# to /etc/coldshelf/hooks.d/, make it executable, and replace the last line
# with your notifier (ntfy, mail, ...). The environment holds only PATH,
# LANG and COLDSHELF_EVENT; the hook has 30 seconds.
event=$(cat)
case "$COLDSHELF_EVENT" in
  verify_problems|smart_warning|error|unknown_drive) ;;
  *) exit 0 ;;
esac
printf '%s\n' "$event" >> /var/lib/coldshelf/attention.jsonl
