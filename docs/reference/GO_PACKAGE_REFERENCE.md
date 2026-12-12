# Go Package Reference

Use the [framework API reference](API_REFERENCE.md) for usage examples and
`go doc` for the exact signatures and comments in the version your application
builds. The published Go modules are the root framework, AI, Core, Memory,
Orchestration, Resilience and Telemetry.

## Look up a symbol

Run these commands from a Go module that uses TruvaG3 Orchestration. The
recovery symbols shown here are available from v0.7.1.

```bash
go list -m github.com/truvaagents/truva-g3/orchestration
go doc github.com/truvaagents/truva-g3/orchestration.ResumeState
go doc github.com/truvaagents/truva-g3/orchestration.WithResumeState
```

The first command shows the selected version or workspace module. The next two
print the snapshot fields and the restore function's signature and contract.
Use `go doc -all github.com/truvaagents/truva-g3/orchestration` to browse all
exported symbols in the package.

## Browse a released version online

The [v0.7.1 package listing](https://pkg.go.dev/github.com/truvaagents/truva-g3/orchestration@v0.7.1)
provides module and version information. pkg.go.dev omits the rendered
documentation for this release under its license policy. For signatures and
comments online, see the
[tagged recovery API source](https://github.com/truvaagents/truva-g3/blob/v0.7.1/orchestration/resume_state.go).
