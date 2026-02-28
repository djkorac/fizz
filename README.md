<p align="center">
  <img src="dist/linux/icon.png" width="128" alt="Fizz">
</p>

<h1 align="center">Fizz</h1>

<p align="center">Click emojis, watch them float across your screen. Share reactions in real-time with others.</p>

<!-- screenshot -->

## Features

- Group system for easy reaction sharing in real-time
- Multi-monitor support with per-display enable/disable
- Configurable emoji size, particle count, and picker behavior
- Favorite and keybind emojis for quick access
- Native rendering per platform for keeping a small application footprint

## Installation

### Linux

Download the latest `fizz-*-linux-amd64.tar.gz` from [Releases](https://github.com/djkorac/fizz/releases), extract it, and run the install script:

```sh
mkdir fizz && tar -xzf fizz-*-linux-amd64.tar.gz -C fizz
cd fizz
./install.sh
```

To uninstall:

```sh
./install.sh --uninstall
```

### Windows

Download the latest `fizz-*-windows-amd64.zip` from [Releases](https://github.com/djkorac/fizz/releases) and extract it. No installation required, just run `fizz.exe`.

## Usage

### Groups

Groups let you share emoji reactions with others in real-time.

- **Create a group:** Right-click the tray icon → "Create Group". A group ID (e.g. `word-word-word`) is generated and copied to your clipboard. Share it with others.
- **Join a group:** Copy a group ID to your clipboard, then tray → "Join Group (from clipboard)".
- **While in a group:** Every emoji you send is broadcast to all group members, and you see theirs on your screens.
- **Leave:** Tray → "Leave Group" to disconnect.

Group status is shown in the tray menu. If the connection drops, it reconnects automatically.

### Emoji picker

Open the picker from the system tray menu ("Open Emoji Picker"). Type to search emojis by name, scroll through the grid, and click one to send it. The emojis spawn on your enabled displays and are sent to everyone in the group.

### Favorites

Click the star icon in the top-right corner of any emoji to favorite it. Favorited emojis always appear at the top of the picker, both when browsing and searching. Click the star again to unfavorite.

### Hotkey bindings

Right-click any emoji in the picker to enter bind mode. Press a key combination (Ctrl, Alt, or both + any key) to bind it. Once bound, a small badge showing the combo appears on the emoji, and pressing that hotkey anywhere on your system fires the emoji instantly - no need to open the picker.

To rebind, right-click the emoji again and press a new combination. To unbind, right-click and press Esc.

### Display selection

Tray → "Displays" lists all connected monitors. Toggle the checkbox next to each one to control where emoji particles appear. Only the primary display is enabled by default.

### Other settings

All configurable from the tray menu:

- **Emoji size** — Small (32px), Medium (48px, default), or Large (64px)
- **Max emojis** — Cap on simultaneous floating particles per display (50–2000, default 500)
- **Close picker when clicking away** — Auto-hide the picker on focus loss (default: on)
- **Keep picker on top** — Keep the picker above other windows (default: on)

Set `FIZZ_DEBUG=1` for debug logging.

## Building from source

**Prerequisites:** Go 1.25+, MinGW (for Windows cross-compile)

```sh
make build-linux    # Linux binary → build/fizz
make build-windows  # Windows binary → build/fizz.exe
make build          # Both
```

## License

This project is licensed under the [GNU General Public License v3.0](LICENSE).
