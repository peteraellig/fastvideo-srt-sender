# fastvideo SRT Sender changelog

## 1.0.17 · 29 December 2026

Version 1.0.17 keeps Sender in sync with Receiver. There are no functional changes to Sender.

[Receiver 1.0.17](https://github.com/peteraellig/fastvideo-srt-receiver/releases/tag/v1.0.17) adds tally lights on phones and support for ETH boxes.

## 1.0.16 · 27 December 2026

This Windows release adds update notifications and fixes issues found during macOS testing.

- Sender checks for updates at startup and daily. Choose **Install** to download and verify the installer. You can turn off the startup prompt under **Updates**.
- Windows stays awake while Sender is running. The display can still turn off.
- Error counters reset after a minute without new errors. Details remain in the log.
- Charts now update in place to reduce the work needed to refresh the display.

## 1.0.14 · 26 December 2026

- Fixed a blank window on startup. You can now reopen the window without interrupting active streams, even if the interface needs to restart.
- Fixed audio drift and stream interruptions caused by jumps in the source clock.
- Encoder check now opens in its own window from General setup.

## 1.0.11 · 25 December 2026

- Send tally to NDI cameras or configure CameraTally transmitters and lamps over USB. Talkback supports USB audio devices.
- Set up PTZ cameras under **General setup → Camera control**. Sender stops active VISCA movements after one second without a control message.
- NDI and OMT inputs now reconnect automatically after a signal loss.

Manuals · [Tally](https://fastvideo.ch/srt-tally.html) · [Talkback](https://fastvideo.ch/srt-talkback.html) · [PTZ](https://fastvideo.ch/srt-ptz.html)

## 0.2.14 · 22 December 2026

- Starting, stopping or reconfiguring a tile no longer interrupts other tiles that share its input. Previously, their video would drop out for about a second.
- Stop responds immediately, even while the tile is connecting.
- If the other end repeatedly closes the connection as soon as it opens, the tile now warns you. This can happen when another device is already sending with the same Stream ID. The sender now retries at most twice per second, down from up to seven times per second.
- With **On request** selected, the sending tile warns you if the receiver never requests a keyframe. For vMix or OBS, select **Key picture every 2 s**.
- The log now explains why each tile failed to connect.

### Also included from 0.2.13

- The app now detects when video processing stalls and restarts it automatically, usually within 6 to 10 seconds. Previously, the stream could freeze while the tile still looked normal.
- After a graphics driver reset, the app resumes using the GPU. Previously, outgoing streams switched to CPU encoding until you restarted the app, and incoming video could stay black.
- The app now keeps a backup of your settings before each change. If a power outage or another issue corrupts the settings file, the app loads the backup at startup and lets you know.
- If the app crashes, it records the cause in the log the next time you start it.

## 0.2.12 · 13 December 2026

- While connected, each tile shows the negotiated SRT latency. If the other end requires a higher latency, the tile also shows your configured value in parentheses.

## 0.2.11 · 13 December 2026

- Each sender tile now sends each video frame immediately, without waiting for audio, and includes the frame length so the receiver can process it without waiting for the next frame. This reduced latency by about 55 ms in testing.
- Audio and video now arrive in sync. Previously, audio could lag behind video by up to 30 ms.

## 0.2.10 · 6 December 2026

- Improved error handling.

## 0.2.9 · 4 December 2026
- Added license information to the main screen
- Corrected the NDI return-feed output level. Audio was 20 dB too loud.
- The return-feed tile now has the same audio meters as the Receiver. Under **Audio to the output**, choose all channels, one stereo pair (1–8), or one mono channel (1–16) routed to both left and right.  
- Each send tile can use an NDI source such as a vMix output. Opening the settings window refreshes the source list.
- The return-feed tile can publish a named output using either OMT or NDI. NDI compresses each frame on the CPU. For 4K, we recommend using a single NDI channel.
- Install the NDI Runtime or [NDI Tools](https://ndi.video/tools/) to use NDI. If the runtime is missing, the source list shows “NDI runtime missing”. Other inputs and outputs remain available.  
- The return-feed tile skips fewer frames under load. Two threads retrieve frames from the GPU and send them to the output in parallel, reusing frame buffers. On an Arc B580, the old output path took about 9 ms per frame. The two parallel stages took 2.7 ms and 3.7 ms respectively.
- Progressive OMT output uses the decoder’s NV12 frames directly. Interlaced video and SDI output still use format conversion.
- Windows now schedules the video threads as playback tasks so they receive more consistent CPU time when vMix is running.  
- Return-feed latency no longer builds up when decoding briefly falls behind. A separate thread retrieves frames from the GPU while the decoder works on the next frame. In a 4K50 throughput test on an Arc B580, the measured peak increased from about 80 to about 400 frames per second.
- If more than 0.3 seconds of buffered stream data accumulates, the Sender discards the backlog, requests a keyframe from the remote encoder and resumes live playback. The log records `BEHIND`.
- **Decoder: Auto** now prefers Intel QSV over Direct3D 11 because QSV retrieves decoded frames faster on Intel GPUs.
- Removing a frame copy from OMT output saves about 1 ms per 4K frame.  
- Intel Quick Sync encoding now follows the NVIDIA path. Each frame is uploaded once, then converted and encoded on the GPU. On systems with multiple Intel GPUs, the Sender selects the one with the most dedicated memory, typically an Arc card.
- Above 1080p, Quick Sync processes two frames at a time. In a 4K50 test on an Arc B580, encoding previously took about 25 ms per frame and dropped roughly one frame in four. It now sustained 50 fps with zero dropped frames and at most one additional frame of latency.
- Send tiles now offer four **Key pictures** settings: on request, every 2 seconds, every second, or intra refresh. Existing configurations using **Intra refresh · key picture every 10 s** or **Every second · 0.1 s buffer** automatically switch to a keyframe every 2 seconds. The first removed option caused a visible jump every 10 seconds. The second made the picture pulse every second.
- Help now explains when to use each setting. Choose **On request** for a small setup using only fastvideo receivers. Use a keyframe every 2 seconds for other receivers or when serving many receivers.
- Corrected the help text about keyframe requests. SRT Bridge has forwarded these requests since version 0.6.0.

## 0.2.2 · 3 December 2026 (internal build)

- The upper-right corner now shows the SRT library version, libsrt 1.5.7
- Closing the application window now shuts down the SRT library cleanly.
- The Sender, Receiver and Bridge now share the same SRT integration code.
- The receive path now also uses Haivision libsrt, completing the application’s migration from gosrt.
- Fixed silent packet drops when gosrt received large 4K frames.
- Renamed **Pacer** to **Send limit**.

## 0.2.0 · 3 December 2026

- The send path moved from gosrt and its custom packet pacer to Haivision libsrt 1.5.7. The installer includes the MPL-2.0-licensed `srt.dll` with mbedTLS for encryption.
- A 4K50 test at 40–50 Mbit/s recorded zero drops and zero retransmissions.
- This version retains all four send tiles, the test pattern with spoken announcements, SDI, OMT, audio and the return-feed receiver.
