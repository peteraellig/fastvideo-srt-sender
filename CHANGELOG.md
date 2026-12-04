# fastvideo SRT Sender – Änderungen

## 0.2.8 · 4. Dezember 2026

- NDI-Ausgang (Rückweg): Ton war 20 dB zu laut, jetzt richtig.
- Rückweg: Pegelanzeige wie beim Receiver, und neue Einstellung «Audio to the output»: alle Kanäle, eine Stereogruppe 1–8 oder ein Kanal 1–16 auf beiden Seiten.

## 0.2.7 · 4. Dezember 2026

- NDI: Sendekacheln können eine NDI-Quelle als Eingang nehmen, z. B. einen vMix-Ausgang. Die Liste wird bei jedem Öffnen des Fensters neu gesucht.
- Rückweg (Empfangskachel): Ausgabe statt über OMT auch über NDI, unter eigenem Namen; entweder OMT oder NDI, nicht beides. NDI komprimiert jedes Bild auf dem Prozessor; bei 4K besser nur einen Kanal verwenden.
- NDI braucht die NDI Runtime oder die NDI Tools (ndi.video/tools). Fehlen sie, steht «NDI runtime missing» in der Liste; alles andere läuft wie bisher.

## 0.2.6 · 4. Dezember 2026

- Rückweg (Empfangskachel): weniger übersprungene Bilder auf ausgelasteten Rechnern: Zurückholen von der Grafikkarte und Senden laufen jetzt gleichzeitig in zwei Abläufen statt nacheinander. Der Speicher für die Bilder wird wiederverwendet, statt für jedes 4K-Bild neu angelegt. Auf einer Arc B580 sank die Ausgabe von rund 9 ms pro Bild auf zwei parallele Stufen von 2,7 und 3,7 ms.
- OMT bekommt das Bild direkt im Format des Decoders (NV12), die Umwandlung entfällt. Halbbilder und SDI werden wie bisher umgewandelt.
- Die Bildabläufe sind bei Windows als Video-Wiedergabe angemeldet und werden neben vMix weniger verdrängt.

## 0.2.5 · 4. Dezember 2026

- Rückweg (Empfangskachel): Die Verzögerung wächst nicht mehr, wenn der Rechner kurz nicht mit dem Decodieren nachkommt. Das Bild wird jetzt in einem eigenen Ablauf von der Grafikkarte geholt, der Decoder arbeitet derweil am nächsten Bild weiter. Gemessen mit 4K50: auf einer Arc B580 vorher höchstens rund 80 Bilder pro Sekunde, jetzt bis rund 400.
- Liegt trotzdem mehr als 0,3 s Stream im Rückstand, wirft der Sender das Wartende weg, fordert bei der Gegenstelle ein Schlüsselbild an und ist danach wieder live. Im Log steht dann «BEHIND».
- Bei «Decoder: Auto» kommt Intel QSV jetzt vor Direct3D 11, weil QSV das Bild auf Intel-Karten schneller zurückgibt.
- Die OMT-Ausgabe verschickt das Bild ohne vorherige Kopie, ein 4K-Bild braucht rund 1 ms weniger.

## 0.2.4 · 4. Dezember 2026

- Intel Quick Sync arbeitet jetzt ganz auf der Grafikkarte, wie NVIDIA: Das Bild wird einmal hochgeladen, dort umgewandelt und direkt kodiert. Bei mehreren Intel-Grafiken nimmt der Sender die mit dem meisten eigenen Speicher, also eine Arc-Karte statt der Grafik im Prozessor.
- Über 1080p sind bei Quick Sync zwei Bilder gleichzeitig in Arbeit. Gemessen mit 4K50 auf einer Arc B580: vorher rund 25 ms pro Bild und etwa jedes vierte Bild verworfen, jetzt 50 Bilder pro Sekunde ohne verworfene Bilder, bei höchstens einem Bild mehr Latenz.

## 0.2.3 · 4. Dezember 2026

- Bei «Key pictures» gibt es noch vier Möglichkeiten: On request, alle 2 s, jede Sekunde, Intra refresh. Weggefallen sind «Intra refresh · key picture every 10 s», wegen des Bildsprungs alle 10 s, und «Every second · 0.1 s buffer», weil das Bild jede Sekunde pulsierte. Wer eine davon eingestellt hatte, bekommt automatisch «alle 2 s».
- Die Hilfe zu «Key pictures» ist neu geschrieben: pro Möglichkeit eine Zeile, wofür sie passt. Dazu die Faustregel: Empfangen nur fastvideo-Programme, dann «On request»; sonst oder bei vielen Empfängern «alle 2 s».
- Behoben: In der Hilfe stand, die SRT Bridge gebe Anforderungen von Schlüsselbildern nicht weiter. Seit Bridge 0.6.0 tut sie das.

## 0.2.2 · 4. Dezember 2026 (gebaut, nicht verteilt)

- Oben rechts steht jetzt die Version der SRT-Bibliothek, zum Beispiel «Version 0.2.2 | libsrt 1.5.7 | Peter Aellig».
- Beim Schliessen des Fensters wird die SRT-Bibliothek sauber beendet.
- Die SRT-Anbindung ist jetzt dieselbe Datei wie in fastvideo SRT Receiver und SRT Bridge.

## 0.2.1 · 3. Dezember 2026

- Auch der Empfangsteil läuft jetzt über libsrt von Haivision, gosrt ist nicht mehr im Programm.
- Behoben: gosrt verwarf beim Empfang grosser 4K-Bilder still Pakete.
- Die Zeile «Pacer» heisst jetzt «Send limit».

## 0.2.0 · 3. Dezember 2026

- Gesendet wird jetzt über libsrt 1.5.7 von Haivision statt über gosrt mit eigenem Pacer. Die Bibliothek wird als srt.dll mitgeliefert. Lizenz MPL-2.0, mit mbedTLS für die Verschlüsselung.
- Gemessen mit 4K50: 40 bis 50 Mbit/s ohne Drops und ohne Neusendungen.
- Alles andere bleibt: 4 Sendekacheln, Testbild mit Ansage, SDI, OMT, Ton, Empfangsteil.
