# <img src="logo/fast_video_SRT.png" width="48" alt=""> fastvideo SRT Sender 1.0.17


Sender streams up to four SRT feeds from the venue to the control room and receives one return feed.

Visit the [fastvideo SRT website](https://fastvideo.ch/srt.html) for a closer look at all three applications and how they work together.

**Manuals** · [Tally](https://fastvideo.ch/srt-tally.html) · [Talkback](https://fastvideo.ch/srt-talkback.html) · [PTZ](https://fastvideo.ch/srt-ptz.html)

**[Download Sender 1.0.17 for Windows](https://github.com/peteraellig/fastvideo-srt-sender/releases/tag/v1.0.17)**

**fastvideo SRT** · [Sender](https://github.com/peteraellig/fastvideo-srt-sender) · [Bridge](https://github.com/peteraellig/srt-bridge/releases/latest) · [Receiver](https://github.com/peteraellig/fastvideo-srt-receiver)

## Use a phone as a tally light

1. In **SRT Receiver 1.0.17**, choose your tally source and enable **ETH box, phone** in the **Tally** panel.
2. Scan the QR code in the **Tally** window with the phone and open the link in its browser.
3. Select the camera you are operating. No app is required.

Receiver connects directly to the tally server for phones and ETH boxes. This works without SRT Bridge. To send tally to SRT Sender as well, enable **Sender** in the same panel. That path uses the Bridge data channel.

## Changelog · 1.0.17 · 29 December 2026

Version 1.0.17 keeps Sender in sync with Receiver. There are no functional changes to Sender.

[Receiver 1.0.17](https://github.com/peteraellig/fastvideo-srt-receiver/releases/tag/v1.0.17) adds tally lights on phones and support for ETH boxes.

[Full changelog](CHANGELOG.md) · [All releases](https://github.com/peteraellig/fastvideo-srt-sender/releases)

## Video and audio

Windows SRT streaming encoder for up to four SDI, OMT or NDI send streams and one SDI, OMT or NDI receive (return)

Each send tile has its own input, quality settings and target. You can send the same SDI input at several bitrates, use a different input for each stream, or combine both approaches.<br>
Using the cog icon in the top right-hand corner of each transmitter tile, you can select the **input source** (the available SDI, OMT and NDI sources are displayed).<br>
You can select the **audio** track: 8 channels/16 channels/stereo groups 1–4/mono tracks 1–8. All audio channels are transmitted in 8 synchronised stereo groups. The bitrate can be selected for each stereo group.<br>
True **CBR** is built in, i.e. when a still image or black screen is transmitted, the bitrate remains constant. Many cheaper hardware encoders or other software products do not always handle this correctly, which then could cause errors in professional decoders.<br>
Built-in **test pattern** with text-to-speech function. The first stereo track plays a spoken message of your choice, whilst all other channels are also identified by voice, stating their channel number (3-16).

![Main window of fastvideo SRT sender](logo/sender.png)

## Data channel setup

Enable **Data channel** in Bridge and use the same data channel link in Sender and Receiver. On the Bridge router, forward TCP for the data channel on the same port number as UDP for SRT. Update the Bridge firewall rule. Sender and Receiver need no inbound port forwarding.

## 4K operation

If you want to stream two UHD channels, each with a video bitrate of 30 Mbit/s, plan for at least 105 Mbit/s of continuously available upload bandwidth, based on approximately 35 Mbit/s gross per channel and a 50% reserve for SRT. If you broadcast one UHD channel at 30 Mbit/s and three HD channels at 10 Mbit/s each simultaneously, that results in a video bitrate of 60 Mbit/s and, with comparable overhead, a gross rate of about 70 Mbit/s. For a typical asymmetric home connection, we recommend a line with 2,500 Mbit/s download and 250 Mbit/s upload speeds.

The sender and receiver now use Haivision libsrt. The previous gosrt transport did not consistently deliver the required picture quality at 4K bitrates. The bridge used in these tests also runs libsrt and includes additional improvements for 4K.<br>
For 4K productions, we recommend to use only one UHD channel per setup. Set **Video bitrate** to at least **25,000 kbit/s (25 Mbit/s)** per UHD channel and **SRT latency** to **more than 300 ms**.<br>
Two UHD channels were tested at up to 60p through the full **Sender → Bridge → Receiver** chain, with both return channels running in HD. GPU capacity was the first limit in these tests.

| Test system | Observed performance |
| --- | --- |
| Core i9 X-series with Quadro RTX 4000 | Two UHD channels reached the GPU's limit. An RTX 50-series card may handle more channels. That configuration has yet to be tested. |
| Core i7-12700 with Intel Arc B580 | Four channels ran well. Two simultaneous UHD channels are possible for this card. |

## Install and start your first stream

1. Download and run the [Windows installer for version 1.0.17](https://github.com/peteraellig/fastvideo-srt-sender/releases/tag/v1.0.17). The application requires 64-bit Windows and the Microsoft Edge WebView2 Runtime. For SDI input or output, install Blackmagic Desktop Video.
2. Set up an SRT listener at the other end. The streamer acts as the **SRT caller** for every connection, including the return stream.
3. Open the settings (⚙) on a send tile. Select an SDI input, an OMT or NDI input, or the test chart, then enter the listener’s host and port. Add a stream ID and passphrase if required. Choose the video quality and audio tracks, then start the tile.
4. To receive a return stream, configure the listener connection on the receive tile and select SDI, OMT or NDI as the output.

## Video, audio and productions

- **Video.** Each send tile encodes H.264 or H.265 in MPEG-TS. At startup, the streamer checks which encoders on your PC can maintain a constant bitrate (CBR). Options include NVIDIA NVENC, Intel Quick Sync and software encoding, depending on the codec and system.
- **Audio.** Select one stereo pair or carry up to 16 channels as eight AAC stereo tracks.
- **Productions.** Save all four send tiles, the receiver settings, the SRT defaults and the preview frame rate together as a named production. Saved production files contain any configured passphrases in plain text.
- **Synchronisation.** Each tile has its own SRT connection, so streams can arrive several frames apart. When cutting live between streams, align the inputs at the receiver. Check the offset again after a restart or a settings change.

Open **Help** in the application for illustrated settings and the results of the synchronisation test. [Illustrated help](web/help.html)

NDI input and output require the separately installed NDI Runtime.

## Build from source

On 64-bit Windows, install the Go version listed in [go.mod](go.mod), MSVC with the Windows SDK, and Blackmagic Desktop Video. From the project directory, run these scripts in PowerShell in the order shown.

```powershell
./media/Build-Media.ps1
./build.ps1
```

For spoken test-chart announcements, extract [the Piper package](https://github.com/peteraellig/fastvideo-srt-sender/releases/download/v0.1.26/fastvideo-piper.zip) into `third_party` so that `third_party/piper/piper.exe` is present before building the installer.

The executables are written to `bin`. To build the Windows installer, install Inno Setup and run `./installer/build-setup.ps1`.

## Licences and FFmpeg source code

The Windows FFmpeg build bundled with version 1.0.17 is compiled without Fraunhofer FDK AAC.

The sender's own code is available under the [BSD Zero Clause License (0BSD)](LICENSE). The installer includes dynamically linked FFmpeg libraries under LGPLv3. The bundled [libsrt and mbedTLS licence notices](third_party/srt/) accompany the SRT runtime. OMT and other bundled components have their own [licence notices](licenses/).

For the 9 November 2026 FFmpeg build, the earlier release provides the [FFmpeg source code](https://github.com/peteraellig/fastvideo-srt-sender/releases/download/v0.1.26/FFmpeg-a35157abb9-source.zip) and the [BtbN build scripts](https://github.com/peteraellig/fastvideo-srt-sender/releases/download/v0.1.26/FFmpeg-Builds-c9fe511406-source.zip), including patches and source locations for dependencies. The [build details](third_party/ffmpeg/BUILD.txt) list the configuration and SHA-256 checksums for all five FFmpeg DLLs.
