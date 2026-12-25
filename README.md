# fastvideo SRT Sender

Sender streams up to four SRT feeds from the venue to the control room and receives one return feed.

Visit the [fastvideo SRT website](https://fastvideo.ch/srt.html) for a closer look at all three applications and how they work together.

**Manuals** · [Tally](https://fastvideo.ch/srt-tally.html) · [Talkback](https://fastvideo.ch/srt-talkback.html) · [PTZ](https://fastvideo.ch/srt-ptz.html)

**[Download Sender 1.0.11 for Windows](https://github.com/peteraellig/fastvideo-srt-sender/releases/tag/v1.0.11)** · [Setup and technical details](GUIDE.md)

**fastvideo SRT** · [Sender](https://github.com/peteraellig/fastvideo-srt-sender) · [Bridge](https://github.com/peteraellig/srt-bridge/releases/latest) · [Receiver](https://github.com/peteraellig/fastvideo-srt-receiver)

## Changelog · 1.0.11 · 25 December 2026

- Send tally to NDI cameras or configure CameraTally transmitters and lamps over USB. Talkback supports USB audio devices.
- Set up PTZ cameras under **General setup → Camera control**. Sender stops active VISCA movements after one second without a control message.
- NDI and OMT inputs now reconnect automatically after a signal loss.

[Full changelog](CHANGELOG.md) · [All releases](https://github.com/peteraellig/fastvideo-srt-sender/releases)
