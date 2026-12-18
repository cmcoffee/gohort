APPNAME   := gohort
VERSION   := $(shell cat version.txt)

# Default output directory
OUTDIR    := build

# Release artifacts: one archive per platform, plus SHA256SUMS
DISTDIR   := $(OUTDIR)/dist

# Where `release` exports its source to before building it. Not the working
# tree: see the comment on the release target.
SRCDIR    := $(OUTDIR)/.src

# What `release` builds. A commit, a tag, or any tree-ish — `make release
# REF=v0.6.344` cuts the artifacts for a tag without checking it out.
REF       ?= HEAD

# Go build flags
GOFLAGS   := -trimpath
LDFLAGS   := -s -w

# Nothing in this tree needs cgo, and leaving it enabled links the host's libc
# into the artifact: a binary built on one distro then carries that glibc's
# floor onto every machine that downloads it, and "one static binary" stops
# being true of the file people actually get. Off everywhere, so a dev build
# and a release build are the same kind of object.
export CGO_ENABLED := 0

# Build with the toolchain go.mod names, not whatever Go the machine has: a
# distribution's Go can be set never to switch (GOTOOLCHAIN=local), and then
# a release ships the standard library of the older one, fixes and all
# missing. auto fetches go.mod's toolchain (checked against the Go checksum
# database) when the local Go is older. Set GOTOOLCHAIN to override.
export GOTOOLCHAIN ?= auto

# What a release covers. Every one of these compiles from this tree today; a
# platform that stops compiling belongs off this list rather than in a release
# that half-works.
PLATFORMS := linux/amd64 linux/arm64 darwin/amd64 darwin/arm64 windows/amd64

.PHONY: all build check clean linux notices publish release release-key vet

# Where `publish` puts a release: the share the dist site serves, which the
# admin page's Software Update reads from (docs/design/software-update.md).
DIST        ?= /mnt/distro/gohort
# The key `publish` signs with. It stays on this machine, never on the share.
RELEASE_KEY ?= $(HOME)/.config/gohort/release.key
# The public keys built into gohort: a release signed with a key not in it is
# one no server can check.
KEYLIST     := core/selfupdate/release_keys.txt
# Where `publish` builds the binaries before copying them to $(DIST).
PUBDIR      := $(OUTDIR)/publish

# Default: build for the current platform
all: build

# go vet before every build, because the two worst bugs this tree has shipped
# were both things vet already knew about and nobody was listening: prompt
# templates whose literal "%" characters fmt parsed as verbs (a numeric-accuracy
# rule delivered with its own examples corrupted), and an app copying its own
# mutex on every call. Both sat for months in packages whose vet output was
# never read.
#
# ~5 seconds. SKIP_VET=1 for a tight edit loop, the same escape hatch shape as
# ALLOW_DIRTY on release.
build: vet notices
	@mkdir -p $(OUTDIR)
	go build $(GOFLAGS) -ldflags "$(LDFLAGS)" -o $(OUTDIR)/$(APPNAME) .
	@echo "Built $(OUTDIR)/$(APPNAME) ($(VERSION))"

linux: vet notices
	@mkdir -p $(OUTDIR)
	GOOS=linux GOARCH=amd64 go build $(GOFLAGS) -ldflags "$(LDFLAGS)" -o $(OUTDIR)/$(APPNAME)_linux_amd64 .
	@echo "Built $(OUTDIR)/$(APPNAME)_linux_amd64"

# Vets the WORKING TREE, private half included. That inclusion is the point:
# `release` vets the export instead, and the export has no private/ in it by
# design — so release-time vetting alone would never look at the private apps,
# which is exactly where two of the four findings that prompted this lived.
vet:
ifndef SKIP_VET
	@go vet ./... || { echo "vet failed — fix it, or SKIP_VET=1 to build anyway"; exit 1; }
endif

# vet + the full test suite. What to run before pushing; `build` gates on vet
# alone so the inner loop stays quick.
check: vet
	go test ./...

# What a downloaded binary has to carry. A compiled gohort contains the object
# code of ~40 modules, each asking for its notice to travel with it, and the
# source tree cannot answer that question — the dependencies are not in it.
# Generated from what is ACTUALLY LINKED, and it FAILS the build if a module's
# license cannot be found rather than shipping a list that looks complete.
notices:
	@mkdir -p $(OUTDIR)
	@go run ./scripts/licensenotice -out $(OUTDIR)/THIRD_PARTY_NOTICES .
	@cp LICENSE NOTICE $(OUTDIR)/

# What actually goes out: one archive per platform, each carrying the binary
# and the three legal files, and a SHA256SUMS over the archives.
#
# It builds an EXPORT OF A COMMIT, not the working tree, and there are two reasons
# rather than one. A release is a commit — an artifact built from a directory
# is attributable to nothing anybody else can check out. And this checkout has
# a private half: `private.go` and the `private/` symlink are gitignored, so
# they are invisible to `git archive` and visible to `go build`. Building the
# working tree would quietly compile the private apps into a public download.
#
# GOWORK=off is the other half of the same idea. A workspace build links
# whatever is in the local checkouts of snugforge, fpdf and goexif, so the
# binary contains code that exists on one machine and the notices say so in as
# many words ("LOCAL WORKING COPY"). A release resolves every module to its
# published version instead — reproducible, and attributable to something a
# reader can go and look at.
#
# The notices are regenerated per platform for the same reason they are
# generated at all: `go list -deps` answers for one GOOS/GOARCH, and the module
# set is not identical across them (Windows links two modules the others do
# not). One notices file copied five ways would be a guess about four of them.
# The generator is compiled once for the HOST and then run with the target's
# GOOS/GOARCH in its environment — `go run` under a cross GOOS builds a tool
# this machine cannot execute.
release:
	@if [ -z "$(ALLOW_DIRTY)" ] && [ -n "$$(git status --porcelain)" ]; then \
	  echo "release: the working tree has uncommitted changes."; \
	  echo "         A release is built from $(REF), so those changes would not be in it."; \
	  echo "         Commit them, or re-run with ALLOW_DIRTY=1 to release HEAD as it stands."; \
	  exit 1; \
	fi
	@rm -rf $(DISTDIR) $(SRCDIR)
	@mkdir -p $(DISTDIR) $(SRCDIR)
	@git archive $(REF) | tar -x -C $(SRCDIR)
	@if [ -e $(SRCDIR)/private.go ] || [ -e $(SRCDIR)/private ]; then \
	  echo "release: the private tree is present in the export — refusing to ship it."; \
	  exit 1; \
	fi
	@echo "  vetting the export"
	@(cd $(SRCDIR) && GOWORK=off go vet ./...) || { \
	  echo "release: go vet failed on the exported source — refusing to ship it."; \
	  exit 1; \
	}
	@(cd $(SRCDIR) && GOWORK=off go build -o $(CURDIR)/$(DISTDIR)/.licensenotice ./scripts/licensenotice)
	@for p in $(PLATFORMS); do \
	  os=$${p%%/*}; arch=$${p##*/}; \
	  name=$(APPNAME)_$(VERSION)_$${os}_$${arch}; \
	  stage=$(CURDIR)/$(DISTDIR)/$$name; \
	  bin=$(APPNAME); \
	  if [ "$$os" = "windows" ]; then bin=$(APPNAME).exe; fi; \
	  echo "  $$os/$$arch"; \
	  mkdir -p $$stage; \
	  (cd $(SRCDIR) && GOWORK=off GOOS=$$os GOARCH=$$arch $(CURDIR)/$(DISTDIR)/.licensenotice -out $$stage/THIRD_PARTY_NOTICES .) || exit 1; \
	  (cd $(SRCDIR) && GOWORK=off GOOS=$$os GOARCH=$$arch go build $(GOFLAGS) -ldflags "$(LDFLAGS)" -o $$stage/$$bin .) || exit 1; \
	  cp $(SRCDIR)/LICENSE $(SRCDIR)/NOTICE $$stage/ || exit 1; \
	  if [ "$$os" = "windows" ] && command -v zip >/dev/null 2>&1; then \
	    (cd $(DISTDIR) && zip -qr $$name.zip $$name) || exit 1; \
	  else \
	    tar -czf $(DISTDIR)/$$name.tar.gz -C $(DISTDIR) $$name || exit 1; \
	  fi; \
	  rm -rf $$stage; \
	done
	@rm -rf $(SRCDIR) $(DISTDIR)/.licensenotice
	@cd $(DISTDIR) && sha256sum $(APPNAME)_$(VERSION)_* > SHA256SUMS
	@echo
	@echo "Release $(VERSION) from $$(git rev-parse --short $(REF)^{}), in $(DISTDIR):"
	@cd $(DISTDIR) && ls -1 $(APPNAME)_$(VERSION)_* SHA256SUMS | sed 's/^/  /'

# Makes the key `publish` signs with: the private key to $(RELEASE_KEY),
# readable by you only, and its public key added to $(KEYLIST). Commit that,
# so the next build trusts it. Run it twice for a spare (RELEASE_KEY=<path>),
# and keep the spare offline: a release signed with it replaces a lost key.
release-key:
	@GOWORK=off go run ./scripts/publish key -out $(RELEASE_KEY) -keys $(KEYLIST)

# Puts a release on the dist site: the same export, vet and checks as
# `release`, bare binaries instead of archives, then scripts/publish copies
# them into $(DIST)/<version>/ and writes the signed manifest and version.txt
# last, so no server sees a version before all of it is there. The version and
# the key list are the EXPORT's: what the binaries say and what they trust.
publish:
	@if [ -z "$(ALLOW_DIRTY)" ] && [ -n "$$(git status --porcelain)" ]; then \
	  echo "publish: the working tree has uncommitted changes."; \
	  echo "         A release is built from $(REF), so those changes would not be in it."; \
	  echo "         Commit them, or re-run with ALLOW_DIRTY=1 to publish HEAD as it stands."; \
	  exit 1; \
	fi
	@[ -d "$(DIST)" ] || { echo "publish: $(DIST) is not there (is the share mounted?)"; exit 1; }
	@rm -rf $(PUBDIR) $(SRCDIR)
	@mkdir -p $(PUBDIR) $(SRCDIR)
	@git archive $(REF) | tar -x -C $(SRCDIR)
	@if [ -e $(SRCDIR)/private.go ] || [ -e $(SRCDIR)/private ]; then \
	  echo "publish: the private tree is present in the export, refusing to ship it."; \
	  exit 1; \
	fi
	@echo "  vetting the export"
	@(cd $(SRCDIR) && GOWORK=off go vet ./...) || { \
	  echo "publish: go vet failed on the exported source, refusing to ship it."; \
	  exit 1; \
	}
	@(cd $(SRCDIR) && GOWORK=off go build -o $(CURDIR)/$(PUBDIR)/.licensenotice ./scripts/licensenotice)
	@(cd $(SRCDIR) && GOWORK=off go build -o $(CURDIR)/$(PUBDIR)/.publish ./scripts/publish)
	@for p in $(PLATFORMS); do \
	  os=$${p%%/*}; arch=$${p##*/}; \
	  stage=$(CURDIR)/$(PUBDIR)/stage/$$os-$$arch; \
	  bin=$(APPNAME); \
	  if [ "$$os" = "windows" ]; then bin=$(APPNAME).exe; fi; \
	  echo "  $$os/$$arch"; \
	  mkdir -p $$stage; \
	  (cd $(SRCDIR) && GOWORK=off GOOS=$$os GOARCH=$$arch $(CURDIR)/$(PUBDIR)/.licensenotice -out $$stage/THIRD_PARTY_NOTICES .) || exit 1; \
	  (cd $(SRCDIR) && GOWORK=off GOOS=$$os GOARCH=$$arch go build $(GOFLAGS) -ldflags "$(LDFLAGS)" -o $$stage/$$bin .) || exit 1; \
	done
	@cp $(SRCDIR)/LICENSE $(SRCDIR)/NOTICE $(PUBDIR)/stage/
	@$(PUBDIR)/.publish release -stage $(PUBDIR)/stage -dist $(DIST) \
	  -version "$$(cat $(SRCDIR)/version.txt)" -commit "$$(git rev-parse --short $(REF)^{})" \
	  -key $(RELEASE_KEY) -keys $(SRCDIR)/$(KEYLIST)
	@rm -rf $(PUBDIR) $(SRCDIR)

# Removes what the build put in $(OUTDIR), and only that. `rm -rf build` would
# be shorter and would also take out the data/, logs/ and gohort.ini of anyone
# who runs the binary where it was built — which is the obvious thing to do
# with a self-contained binary, and a database is not a build artifact.
clean:
	rm -rf $(DISTDIR) $(SRCDIR) $(PUBDIR)
	rm -f $(OUTDIR)/$(APPNAME) $(OUTDIR)/$(APPNAME)_* $(OUTDIR)/$(APPNAME).exe
	rm -f $(OUTDIR)/THIRD_PARTY_NOTICES $(OUTDIR)/LICENSE $(OUTDIR)/NOTICE
	@rmdir $(OUTDIR) 2>/dev/null || true
