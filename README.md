# fastvideo SRT sender 0.1.25

Audio meters update with each preview frame. With the preview disabled, they update once per second.

Visit the [fastvideo SRT website](https://fastvideo.ch/srt.html) for an overview of the package.

The fastvideo SRT package includes three Windows applications. The bridge routes streams between the two endpoints. Each application has its own download.

- [fastvideo SRT Sender](https://github.com/peteraellig/fastvideo-srt-sender) sends up to four SDI feeds from the venue and receives one return feed.
- [fastvideo SRT bridge](https://github.com/peteraellig/srt-bridge/releases/latest) connects senders and receivers and lets you route inputs to outputs in the matrix.
- [fastvideo SRT Receiver](https://github.com/peteraellig/fastvideo-srt-receiver) decodes up to four incoming streams and can send one return feed to the venue.

Windows SRT streaming encoder for up to four SDI or OMT send streams and one SDI or OMT receive (return)

Each send tile has its own input, quality settings and target. You can send the same SDI input at several bitrates, use a different input for each stream, or combine both approaches.  
Using the cog icon in the top right-hand corner of each transmitter tile, you can select the **input source** (the available SDI and OMT sources are displayed).  
You can select the **audio** track: 8 channels/16 channels/stereo groups 1–4/mono tracks 1–8. All audio channels are transmitted in 8 synchronised stereo groups. The bitrate can be selected for each stereo group.  
True **CBR** is built in, i.e. when a still image or black screen is transmitted, the bitrate remains constant. Many cheaper hardware encoders or other software products do not always handle this correctly, which then could cause errors in professional decoders.  
Built-in **test pattern** with text-to-speech function. The first stereo track plays a spoken message of your choice, whilst all other channels are also identified by voice, stating their channel number (3-16).

![Main window of fastvideo SRT sender](logo/sender.png)

## Install and start your first stream

1. Download and run the [Windows installer for version 0.1.25](https://github.com/peteraellig/fastvideo-srt-sender/releases/tag/v0.1.25). The application requires 64-bit Windows and the Microsoft Edge WebView2 Runtime. For SDI input or output, install Blackmagic Desktop Video.
2. Set up an SRT listener at the other end. The streamer acts as the **SRT caller** for every connection, including the return stream.
3. Open the settings (⚙) on a send tile. Select an SDI input, an OMT input or the test chart, then enter the listener’s host and port. Add a stream ID and passphrase if required. Choose the video quality and audio tracks, then start the tile.
4. To receive a return stream, configure the listener connection on the receive tile and select SDI or Open Media Transport (OMT) as the output.

## Video, audio and productions

- **Video.** Each send tile encodes H.264 or H.265 in MPEG-TS. At startup, the streamer checks which encoders on your PC can maintain a constant bitrate (CBR). Options include NVIDIA NVENC, Intel Quick Sync and software encoding, depending on the codec and system.
- **Audio.** Select one stereo pair or carry up to 16 channels as eight AAC stereo tracks.
- **Productions.** Save all four send tiles, the receiver settings, the SRT defaults and the preview frame rate together as a named production. Saved production files contain any configured passphrases in plain text.
- **Synchronisation.** Each tile has its own SRT connection, so streams can arrive several frames apart. When cutting live between streams, align the inputs at the receiver. Check the offset again after a restart or a settings change.

Open **Help** in the application for illustrated settings and the results of the synchronisation test. [Illustrated help](web/help.html)

## Build from source

On 64-bit Windows, install the Go version listed in [go.mod](go.mod), MSVC with the Windows SDK, and Blackmagic Desktop Video. From the project directory, run these scripts in PowerShell in the order shown.

```powershell
./media/Build-Media.ps1
./build.ps1
```

For spoken test-chart announcements, extract [the Piper package](https://github.com/peteraellig/fastvideo-srt-sender/releases/download/v0.1.25/fastvideo-piper.zip) into `third_party` so that `third_party/piper/piper.exe` is present before building the installer.

The executables are written to `bin`. To build the Windows installer, install Inno Setup and run `./installer/build-setup.ps1`.

## Licences and FFmpeg source code

The sender's own code is available under the [BSD Zero Clause License (0BSD)](LICENSE). The installer includes dynamically linked FFmpeg libraries under LGPLv3. OMT and other bundled components have their own [licence notices](licenses/).

For the 9 November 2026 FFmpeg build, the release includes the [FFmpeg source code](https://github.com/peteraellig/fastvideo-srt-sender/releases/download/v0.1.25/FFmpeg-a35157abb9-source.zip) and the [BtbN build scripts](https://github.com/peteraellig/fastvideo-srt-sender/releases/download/v0.1.25/FFmpeg-Builds-c9fe511406-source.zip), including patches and source locations for dependencies. The [build details](third_party/ffmpeg/BUILD.txt) list the configuration and SHA-256 checksums for all five FFmpeg DLLs.
