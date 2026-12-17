# definitions/

Definitions are retired (ADR-0091 step 12): agents are roles on a repo, and clients are a Go table (`core/internal/agentsvc/clients.go`). This directory stays, holding only this file, so the provisioner's `definitions/` listing keeps working until slice 7 removes it. Core no longer reads it.
