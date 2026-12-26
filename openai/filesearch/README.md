# openai/filesearch

Questions to a knowledge base, answered with OpenAI's Responses API and its `file_search` tool.

```go
import "github.com/wordgate/qtoolkit/openai/filesearch"

result, err := filesearch.Ask(ctx, "install", "How do I install the app?",
    filesearch.WithSystemPrompt("Answer briefly."),
    filesearch.WithHistory([]filesearch.Message{{Role: "user", Content: "Hi"}}),
    filesearch.WithImage("https://example.com/screenshot.png"), // OpenAI downloads it
)
```

`Result` has `Content`, `Citations` (file name, score, text of each retrieved chunk) and `Score`, the highest of
those scores, 0 if nothing matched.

## Configuration

`openai.filesearch.*`, one entry under `stores` per vector store; see
[`filesearch_config.yml`](filesearch_config.yml). Read from viper on each call. The stores are created and filled
outside this module.

## Errors

A missing key (named in the error), an HTTP error (by its status only), a response whose status is not `completed`
and an answer without text are errors. A request ends after 60 seconds, or earlier with its context.
