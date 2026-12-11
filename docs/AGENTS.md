# AGENTS.md — `docs/`

Applies to documentation under `docs/` and extends the repository's
[root guidance](../AGENTS.md). Keep its documentation writing standard and
commit sign-off requirement. More specific instructions still apply where present.

## Teach through a practical problem

Help a developer understand the feature, use it successfully and adapt it to
more demanding cases. Assume the reader may be new to TruvaG3. State any Go,
Kubernetes or other prerequisite knowledge, and link to an introduction when
needed. Use simple English throughout, including advanced sections. Write
connected explanations between code samples. Tables and checklists should help
the reader follow the explanation, not leave them to infer how the pieces fit.

For a tutorial or how-to guide, use this progression where it fits:

1. **Purpose and outcome.** Describe a concrete problem and what the reader will
   build or accomplish. Explain when the feature is useful.
2. **Concepts and prerequisites.** Define the terms needed for the example. List
   required services, configuration and setup before commands depend on them.
3. **A small working example.** Walk through one consistent scenario in logical
   steps. Explain what each important code block does and why it is needed.
4. **Run and verify.** Show how to run the example, what success looks like and
   how to inspect the result. Label sample output so it is not mistaken for an
   observed test result.
5. **Extend the example.** Add relevant advanced cases such as custom backends,
   concurrency, recovery, authorization or performance. Explain the choices,
   trade-offs and responsibilities involved.
6. **Troubleshoot and look up details.** Connect common symptoms to their causes
   and remedies. Provide or link to precise API, configuration and limit details.

Use headings and reading paths so experienced developers can find advanced
material directly. Keep references concise and searchable. Architecture docs
should explain the flow and reasons behind design choices before detailed
contracts. Do not force every document into the tutorial structure above.

## Make code samples understandable and usable

- Introduce each sample with its purpose and assumptions. Explain important
  behavior after the sample, including the expected result.
- Use consistent names and data as the scenario develops. Provide necessary
  imports, configuration, initialization and wiring, or link to the exact earlier
  step that supplies them.
- Say where code belongs: a file, function, hook or startup path. Distinguish a
  complete runnable example from a fragment intended for existing code.
- Identify placeholders and application-owned functions explicitly. Explain what
  the reader must implement; never present an illustrative helper as a public
  framework API.
- Include meaningful error handling and cleanup where relevant. Explain what
  the framework handles and what the application must handle. Keep essential
  correctness or security requirements beside the step they affect.
- Check API names, signatures, configuration and behavior against current code.
  Compile or run executable samples when practical using the applicable
  repository workflow. Record what was checked and disclose external
  prerequisites or checks that could not be completed.
- Use diagrams when they clarify interactions or execution order, and explain
  them in prose. Code and diagrams support the explanation; they do not replace it.

## Connect guides to existing examples

Before inventing a separate implementation, look for a relevant example under
`examples/` at the repository root and read its code and nearest `AGENTS.md`.

- Link to the example directory and the specific files or named functions that
  implement the feature. Follow the existing documentation site's link format
  so links work both on GitHub and in the published docs.
- Explain what the example demonstrates and how its parts map to the tutorial.
  Link to a complete implementation while keeping the guide self-contained.
- For runnable examples, show supported `setup.sh` commands and required
  configuration. Verify commands from the script, its `help` output or its
  documentation; verbs vary, and running a script without arguments may deploy
  it. For shared or support directories, refer to their documented integration
  workflow; do not invent a standalone deployment command.
- Explain intentional simplifications, omitted setup and differences between
  the snippet and the complete example. Clearly identify mock or demonstration
  behavior and any limitations that matter when adapting it.
- Verify that references still match the current implementation. Do not copy
  stale code simply because it is in an example. Resolve a discrepancy in scope
  or report it explicitly before recommending the pattern.

## Review from both readers' perspectives

Before handing off a documentation change, check that a junior developer can
explain the concept, place the code correctly, follow the steps and recognize
success without guessing missing setup. Also check that an experienced developer
can find the relevant extension points, exact behavior, limits and trade-offs.
Preserve technical accuracy while improving the explanation. Avoid adding
unrelated operational procedures or advanced cases just to make a guide longer.

Keep assistant guidance files out of the published documentation. The docs-site
configuration excludes `**/AGENTS.md` from content discovery, including nested
guidance files.
