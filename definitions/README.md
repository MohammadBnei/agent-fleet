# definitions/

Definitions are retired (ADR-0091 step 12): agents are roles on a repo, and clients are a Go table (`core/internal/definitions/clients.go`). This directory stays, holding only this file, so the provisioner's `definitions/` listing keeps working until slice 7 removes it; any other file here fails CI (`core/internal/definitions/repo_test.go`).
