#!/bin/sh
set -eu
umask 077

backup_dir=${1:?missing backup directory}
archive="$backup_dir/install.tar.gz"
set --
for path in data/opt/citation-gemini data/alsa_looper.sh data/home/chrome \
            chrome/lib/libassistant.so chrome/process.json tmp/citation-native-capture.log; do
    if [ -e "/$path" ] || [ -L "/$path" ]; then
        set -- "$@" "$path"
    fi
done

# Snapshot the affected paths in RAM so existing files do not consume more flash.
tar -czf "$archive" -C / -T /dev/null "$@"
sha256sum "$archive"
