---
name: qtoolkit-module
description: Use when creating a qtoolkit module, wrapping a third-party SDK or service in one, or changing a module's configuration loading or public API. Has the code templates and the completion checklist.
---

# qtoolkit Module Development

## Workflow

### 1. Understand Intent

Ask clarifying questions:
- What third-party service/SDK to wrap?
- What operations are needed? (list specific use cases)
- Is this a new module or extending an existing one?

### 2. Research Third-Party SDK

Find and understand the SDK:
- Official documentation and examples
- Authentication methods (API key, OAuth, IMDS)
- Rate limits and error handling
- Required permissions/scopes

### 3. Plan and Confirm Config

Print the proposed YAML configuration format for user confirmation:

```yaml
# Proposed configuration for <module_name>
<module_name>:
  api_key: "YOUR_API_KEY"
  # ... other required fields
```

Get explicit approval before proceeding.

### 4. Test-First Development

```bash
mkdir <module_name> && cd <module_name>
go mod init github.com/wordgate/qtoolkit/<module_name>
cd .. && go work use ./<module_name>
```

Write `<module_name>_test.go` first, run it and see it fail, then implement. The repository's CLAUDE.md says how
tests run (not on the Mac).

The design rules (less is more, no backward compatibility, viper only) are in the repository's CLAUDE.md.

## Code Templates

See [references/module-pattern.md](references/module-pattern.md) for:
- Directory structure
- go.mod template
- Main implementation with lazy loading
- Builder pattern for complex operations
- Test patterns with mock servers
- Config YAML template
- AWS service pattern (2-level fallback)
- Multi-instance pattern (like SQS queues)

## Checklist

Before completion, verify:

- [ ] `go.mod` uses `go 1.26.0`
- [ ] Package doc with usage examples
- [ ] Defined error variables (`ErrXxx`)
- [ ] Config struct with YAML tags
- [ ] `loadConfigFromViper()` with validation
- [ ] `sync.Once` lazy initialization
- [ ] `SetConfig()` for testing only
- [ ] Minimal public API surface
- [ ] Tests with `resetState()` isolation
- [ ] Tests use `httptest.NewServer` for mocking
- [ ] `<module_name>_config.yml` template
- [ ] Added to `go.work`
