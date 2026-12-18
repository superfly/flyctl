#!/bin/sh
# Finishes 'fly sprites file push' for a file over the file API's size limit.
# flyctl uploads the parts as STAGE.0, STAGE.1 and so on, beside the
# destination, then runs this as root in the sprite:
#
#   join STAGE PARTS SHA256 DEST   put the parts together as DEST
#   clean STAGE                    remove what a failed push left

set -e

# Removes the parts, and the temporary files the file API sometimes leaves
# beside them when it fails to write one. The names go through xargs because a
# very large push has too many for one command.
clean() {
	printf '%s\0' "$stage".* "${stage%/*}/.${stage##*/}".* | xargs -0 rm -f --
}

# Joins the parts and moves the result to DEST only if its checksum matches.
join() {
	parts=$1 want=$2 dest=$3

	# This keeps running when flyctl goes away. A clean run by flyctl meanwhile
	# makes the join fail, but the next append would bring the file back.
	trap clean EXIT

	# The first part becomes the file, because the file API gave it the mode and
	# owner a file written there should have. It is renamed before anything is
	# added to it, as an earlier try at uploading it may still land.
	mv -- "$stage.0" "$stage.joined"

	# Removing each part once it is added means the join needs room for one
	# extra part, not a second copy of the file.
	i=1
	while [ "$i" -lt "$parts" ]; do
		cat -- "$stage.$i" >> "$stage.joined"
		rm -f -- "$stage.$i"
		i=$((i + 1))
	done

	sum=$(sha256sum < "$stage.joined")
	if [ "${sum%% *}" != "$want" ]; then
		echo "the uploaded parts don't match the local file" >&2
		exit 1
	fi

	sync "$stage.joined"
	mv -fT -- "$stage.joined" "$dest"
	sync "$(dirname -- "$dest")"

	# flyctl looks for this, because a command cut short by the sprite stopping
	# can report success.
	echo joined
}

mode=$1
stage=$2
shift 2

case $mode in
join) join "$@" ;;
clean) clean ;;
*)
	echo "unknown mode: $mode" >&2
	exit 2
	;;
esac
