#!/bin/bash
# Builds Huddle and installs it, with its icon, for this user.
set -e
cd "$(dirname "$(readlink -f "$0")")"
bin=$HOME/.local/bin share=$HOME/.local/share
mkdir -p "$bin" "$share/applications" "$share/icons/hicolor/scalable/apps" "$share/icons/hicolor/128x128/apps"
go build -o "$bin/.huddle.new" .
mv "$bin/.huddle.new" "$bin/huddle" # a running Huddle keeps working
install -m 755 desktop/huddle-open "$bin/huddle-open"
install -m 644 logos/3-bubbles.svg "$share/icons/hicolor/scalable/apps/huddle.svg"
rsvg-convert -w 128 logos/3-bubbles.svg -o "$share/icons/hicolor/128x128/apps/huddle.png"
sed "s|HOME/|$HOME/|" desktop/huddle.desktop >"$share/applications/huddle.desktop"
update-desktop-database "$share/applications" 2>/dev/null || true
gtk-update-icon-cache -qtf "$share/icons/hicolor" 2>/dev/null || true
echo "Installed. Run: huddle"
