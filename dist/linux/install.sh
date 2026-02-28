#!/bin/sh
set -eu

SCRIPT_DIR="$(cd "$(dirname "$0")" && pwd)"
PREFIX="${HOME}/.local"

BIN_SRC="${SCRIPT_DIR}/fizz"
ASSETS_SRC="${SCRIPT_DIR}/assets"
ICON_SRC="${SCRIPT_DIR}/icon.png"
DESKTOP_SRC="${SCRIPT_DIR}/fizz.desktop"

BIN_DST="${PREFIX}/bin/fizz"
ASSETS_DST="${PREFIX}/bin/assets"
ICON_DST="${PREFIX}/share/icons/hicolor/512x512/apps/fizz.png"
DESKTOP_DST="${PREFIX}/share/applications/fizz.desktop"
CACHE_DIR="${XDG_CACHE_HOME:-${HOME}/.cache}/fizz"

usage() {
    echo "Usage: $0 [--install | --uninstall | --help]"
    echo ""
    echo "Install or uninstall Fizz to ${PREFIX}."
    echo ""
    echo "  --install     Install Fizz (default)"
    echo "  --uninstall   Remove installed files"
    echo "  --help        Show this help"
}

update_caches() {
    if command -v update-desktop-database >/dev/null 2>&1; then
        update-desktop-database "${PREFIX}/share/applications" 2>/dev/null || true
    fi
    if command -v gtk-update-icon-cache >/dev/null 2>&1; then
        gtk-update-icon-cache -f -t "${PREFIX}/share/icons/hicolor" 2>/dev/null || true
    fi
}

install() {
    if [ ! -f "${BIN_SRC}" ]; then
        echo "Error: fizz binary not found at ${BIN_SRC}" >&2
        echo "Run this script from the extracted release archive directory." >&2
        exit 1
    fi
    if [ ! -d "${ASSETS_SRC}" ]; then
        echo "Error: assets directory not found at ${ASSETS_SRC}" >&2
        echo "Run this script from the extracted release archive directory." >&2
        exit 1
    fi

    mkdir -p "${PREFIX}/bin"
    mkdir -p "$(dirname "${ICON_DST}")"
    mkdir -p "$(dirname "${DESKTOP_DST}")"

    echo "Installing ${BIN_SRC} -> ${BIN_DST}"
    cp "${BIN_SRC}" "${BIN_DST}"
    chmod +x "${BIN_DST}"

    echo "Installing ${ASSETS_SRC} -> ${ASSETS_DST}"
    cp -r "${ASSETS_SRC}" "${ASSETS_DST}"

    echo "Installing ${ICON_SRC} -> ${ICON_DST}"
    cp "${ICON_SRC}" "${ICON_DST}"

    echo "Installing ${DESKTOP_SRC} -> ${DESKTOP_DST}"
    cp "${DESKTOP_SRC}" "${DESKTOP_DST}"

    update_caches

    echo "Done. Make sure ${PREFIX}/bin is in your PATH."
}

uninstall() {
    for f in "${BIN_DST}" "${ICON_DST}" "${DESKTOP_DST}"; do
        if [ -f "${f}" ]; then
            echo "Removing ${f}"
            rm "${f}"
        else
            echo "Not found, skipping: ${f}"
        fi
    done
    if [ -d "${ASSETS_DST}" ]; then
        echo "Removing ${ASSETS_DST}"
        rm -r "${ASSETS_DST}"
    else
        echo "Not found, skipping: ${ASSETS_DST}"
    fi
    if [ -d "${CACHE_DIR}" ]; then
        echo "Removing ${CACHE_DIR}"
        rm -r "${CACHE_DIR}"
    fi

    update_caches

    echo "Done."
}

ACTION="install"
if [ $# -gt 0 ]; then
    case "$1" in
        --install)   ACTION="install" ;;
        --uninstall) ACTION="uninstall" ;;
        --help|-h)   usage; exit 0 ;;
        *)           echo "Unknown option: $1" >&2; usage >&2; exit 1 ;;
    esac
fi

"${ACTION}"
