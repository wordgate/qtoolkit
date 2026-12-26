# ai

Translates the text of emails with an OpenAI-compatible chat model.

```go
import "github.com/wordgate/qtoolkit/ai"

subject, err := ai.TranslateEmailSubject(ctx, "Your order", "zh")
body, err := ai.TranslateEmailBody(ctx, html, "ja", ai.TranslateWithStyle("casual"))
```

The body keeps its HTML tags, template variables, links and addresses. The subject is formal and the body
professional unless `TranslateWithStyle` says otherwise: `formal`, `casual`, `technical`, `marketing`, `academic`,
`creative`, `concise`, `friendly`, `professional`. A language code without a known name is given to the model as is.

## Configuration

`ai.default` names the provider (`openai` if empty), configured under `ai.providers.<name>`; see
[`ai_config.yml`](ai_config.yml). Both are read from viper on each call. No environment variable is read for the
configuration.

## Errors

Every failure is returned, with no text:

- a missing `api_key` or `model` (the error names the key) or a `base_url` that is not a URL;
- an HTTP error, by its status only: the provider's answer can repeat the key or the mail;
- a `finish_reason` other than `stop`, such as a cut-off (`length`) or filtered answer, or an answer without text.

A call that hits 429, a 5xx or a broken connection is retried twice. There is no deadline of its own: pass a
context that has one.
