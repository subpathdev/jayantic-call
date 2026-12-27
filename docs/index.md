# jayantic-call

The call service of the Jayantic voice assistant: one WebSocket per call, a streaming pipeline from speech to speech with barge-in, and tool calls with a spoken confirmation before anything changes.

| Page | What it answers |
| :--- | :--- |
| [Architecture](architecture.md) | The pipeline and the layers |
| [Protocol](protocol.md) | The WebSocket protocol |
| [Deployment](deploy.md) | Image, Helm chart, releases, dashboard |
| [Metrics](metrics.md) | What the service measures |

All settings, the login and the tool rules are in the [README](https://github.com/subpathdev/jayantic-call/blob/main/README.md).
