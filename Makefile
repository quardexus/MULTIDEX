# Multidex Multi-App Platform — Makefile

BINARY_APP=multidex-app
BUILD_DIR=./bin

.PHONY: help build build-app build-unix build-app-unix clean run install lint fmt vet check

help: ## Show available commands
	@node -e "const fs=require('fs');const rows=fs.readFileSync('$(firstword $(MAKEFILE_LIST))','utf8').split(/\r?\n/).map(line=>line.match(/^([A-Za-z_-]+):.*?## (.+)$$$$/)).filter(Boolean).sort((a,b)=>a[1].localeCompare(b[1]));console.log('Available commands:');for(const row of rows)console.log('  '+row[1].padEnd(18)+' '+row[2]);"

build: build-app ## Build the unified GUI/TUI/server binary on Windows

build-app: ## Build desktop app on Windows (webview)
	@echo "Building Multidex app..."
	@node scripts/build-app.js --output $(BUILD_DIR)/$(BINARY_APP).exe

build-unix: build-app-unix ## Build the unified GUI/TUI/server binary on macOS/Linux

build-app-unix: ## Build desktop app on macOS/Linux (CGO: Xcode CLT / gtk3+webkit2gtk dev packages)
	@echo "Building Multidex app..."
	@node scripts/build-app.js --output $(BUILD_DIR)/$(BINARY_APP)

run: build-app ## Build and run the foreground server mode
	@$(BUILD_DIR)/$(BINARY_APP).exe --server

install: ## Download dependencies
	@go mod download

lint: ## Run golangci-lint
	@golangci-lint run ./...

fmt: ## Format code
	@gofmt -s -w .

vet: ## Run go vet
	@go vet ./...

check: fmt vet ## Verify formatting and static checks
	@echo "All checks passed."

clean: ## Remove build artifacts
	@node -e "const fs=require('fs');for(const p of ['$(BUILD_DIR)','coverage.out','coverage.html'])fs.rmSync(p,{recursive:true,force:true});"
