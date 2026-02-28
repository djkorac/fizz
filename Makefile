# Project Name
BINARY_NAME=fizz

# Build Directories
BUILD_DIR=build

# Go Parameters
GOCMD=go
GOBUILD=$(GOCMD) build
GOCLEAN=$(GOCMD) clean

# Windows Cross-Compilation Settings (MinGW)
WIN_CC=x86_64-w64-mingw32-gcc
WIN_WINDRES=x86_64-w64-mingw32-windres
WIN_GOOS=windows
WIN_GOARCH=amd64

# Linux Native Settings
LINUX_GOOS=linux
LINUX_GOARCH=amd64

# Default URL if not provided via command line
SERVER_URL ?= https://ws.getfizz.net
PACKAGE_PATH := fizz/config
LDFLAGS := -X '$(PACKAGE_PATH).defaultServerURL=$(SERVER_URL)'

# Windows GUI mode (hides console window). Set WIN_GUI=0 to disable for dev.
WIN_GUI ?= 1
ifeq ($(WIN_GUI),1)
  WIN_LDFLAGS := $(LDFLAGS) -H=windowsgui
else
  WIN_LDFLAGS := $(LDFLAGS)
endif

.PHONY: all build build-linux build-windows windres clean help install-deps

all: build

help: ## Show this help message
	@echo 'Usage: make [target]'
	@echo ''
	@echo 'Targets:'
	@awk 'BEGIN {FS = ":.*?## "} /^[a-zA-Z_-]+:.*?## / {printf "\033[36m%-20s\033[0m %s\n", $$1, $$2}' $(MAKEFILE_LIST)

build: build-linux build-windows ## Build for both Linux and Windows

build-linux: ## Build the native Linux binary
	@echo "Building for Linux..."
	@mkdir -p $(BUILD_DIR)
	GOOS=$(LINUX_GOOS) GOARCH=$(LINUX_GOARCH) $(GOBUILD) -ldflags="$(LDFLAGS)" -o $(BUILD_DIR)/$(BINARY_NAME) .
	@echo "Linux binary created at $(BUILD_DIR)/$(BINARY_NAME)"

build-windows: ## Build the Windows binary using MinGW (requires mingw64-gcc)
	@echo "Building for Windows..."
	@mkdir -p $(BUILD_DIR)
	@if command -v $(WIN_CC) > /dev/null; then \
		CGO_ENABLED=1 GOOS=$(WIN_GOOS) GOARCH=$(WIN_GOARCH) CC=$(WIN_CC) $(GOBUILD) -ldflags="$(WIN_LDFLAGS)" -o $(BUILD_DIR)/$(BINARY_NAME).exe .; \
		echo "Windows binary created at $(BUILD_DIR)/$(BINARY_NAME).exe"; \
	else \
		echo "Error: $(WIN_CC) not found. Please run 'make install-deps' or install mingw64-gcc manually."; \
		exit 1; \
	fi

windres: ## Rebuild Windows resource file (icon) from fizz_windows.rc
	$(WIN_WINDRES) -o fizz_windows.syso fizz_windows.rc

clean: ## Remove build artifacts
	@echo "Cleaning..."
	@$(GOCLEAN)
	@rm -rf $(BUILD_DIR)

install-deps: ## Install necessary dependencies for Fedora (MinGW, X11 libs)
	@echo "Installing dependencies (requires sudo)..."
	sudo dnf install -y mingw64-gcc libX11-devel libXrandr-devel libXcursor-devel libXi-devel libXinerama-devel libXxf86vm-devel