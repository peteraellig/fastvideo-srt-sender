# fastvideo SRT streamer

Windows SRT streaming encoder for up to four SDI send streams and one SDI receive (return)

Mit fastvideo SRT streamer lassen sich unter Windows bis zu vier SRT-Streams gleichzeitig senden und ein weiterer empfangen. Jede Sendekachel hat ihren eigenen Eingang, ihre eigene Qualität und ihr eigenes Ziel. So lässt sich dasselbe SDI-Signal in mehreren Bitraten verteilen oder jeder Stream aus einem anderen Eingang speisen.

![Hauptfenster von fastvideo SRT streamer](logo/main.png)

## Installation und erster Stream

1. Den [Windows-Installer für Version 0.1.9](https://github.com/peteraellig/fastvideo-srt-streamer/releases/tag/v0.1.9) herunterladen und ausführen. Das Programm benötigt Windows x64 und die Microsoft Edge WebView2 Runtime. Für SDI muss Blackmagic Desktop Video installiert sein.
2. Auf der Gegenstelle einen SRT-Listener einrichten. Der Streamer baut jede Verbindung als **Caller** auf, auch beim Empfang.
3. In einer Sendekachel das Zahnrad öffnen, einen SDI-Eingang oder das Testbild wählen und Host, Port sowie bei Bedarf Stream-ID und Passphrase des Listeners eintragen. Qualität und Tonspuren einstellen und die Kachel starten.
4. Zum Empfang die Verbindung in der Empfangskachel konfigurieren und SDI oder Open Media Transport (OMT) als Ausgang wählen.

## Bild, Ton und Betrieb

- H.264 oder H.265 in MPEG-TS. Beim Start prüft das Programm, welche Encoder auf dem PC konstante Bitrate liefern. Es unterstützt NVIDIA NVENC, Intel Quick Sync und Software-Encoding je nach Codec und System.
- AAC-Ton von einem Stereopaar bis zu 16 Kanälen in acht Stereospuren.
- Eine Produktion speichert die vier Sendekacheln, den Empfänger, die SRT-Vorgaben und die Vorschaurate. Gespeicherte Produktionsdateien enthalten konfigurierte Passphrasen im Klartext.
- Für Live-Schnitte mit mehreren Streams den zeitlichen Versatz am Empfänger abgleichen. Die Streams haben unabhängige SRT-Verbindungen und können um mehrere Bilder versetzt ankommen. Nach einem Neustart oder einer Änderung den Versatz erneut prüfen.

Die integrierte **Help** erklärt die Einstellungen und die Synchronisationsmessung. [Hilfetext mit Abbildungen](web/help.html)

## Aus dem Quellcode bauen

Unter Windows x64 werden Go (Version siehe go.mod), MSVC mit Windows SDK und Blackmagic Desktop Video benötigt. Im Projektverzeichnis zuerst `./media/Build-Media.ps1`, dann `./build.ps1` in PowerShell ausführen. Die Programme liegen anschliessend in `bin`. Für das Installationspaket mit Inno Setup `./installer/build-setup.ps1` aufrufen.

## Lizenzen und FFmpeg-Quellcode

Der eigene Programmcode steht unter der [BSD Zero Clause License (0BSD)](LICENSE). Der Installer verwendet dynamisch gelinkte FFmpeg-Bibliotheken unter LGPLv3. Für OMT und weitere mitgelieferte Komponenten gelten die jeweiligen [Lizenztexte](licenses/).

Zum Build vom 9. November 2026 gehören der [FFmpeg-Quellcode](https://github.com/peteraellig/fastvideo-srt-streamer/releases/download/v0.1.9/FFmpeg-a35157abb9-source.zip) und die [BtbN-Build-Skripte mit Patches und Bezugsquellen der Abhängigkeiten](https://github.com/peteraellig/fastvideo-srt-streamer/releases/download/v0.1.9/FFmpeg-Builds-c9fe511406-source.zip). Die [Build-Daten](third_party/ffmpeg/BUILD.txt) nennen die Konfiguration und SHA-256-Prüfsummen der fünf DLLs.
