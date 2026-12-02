// Test chart: the input "chart" of a send tile, drawn after the IDentify 4 picture (Z:\Projects\ID4\src\PatternRenderer.cs),
// always 1920x1080 at the chosen rate (1080i/p 50, 59.94, 60).
//
//   colour bars (7 x 240 px, the 8th column is the ground) · grey ramp · moving colour strip (hue turns once in 8 s)
//   · the tile's own text (title, subtitle; feed and program top right) · clock HH:MM:SS · date
//
// Everything static is drawn once with GDI into a BGRA canvas and converted to UYVY (the master). Per picture only the
// strip rows (400 phases, prepared once), the clock digits (11 sprites, prepared once) and, at midnight, the date line
// are written. Interlaced: each field shows the strip at its own instant (upper field first).
// Sound, 16 channels: on channels 1+2 the announcement (a WAV file rendered by Piper, if given; peak -6 dBFS) and 1 s
// silence, then 1 kHz at -18 dBFS: both 3 s, left 2 s, right 2 s, silence 1 s; then again. Channels 3-16: "This is
// track N" (WAV files, peak -6 dBFS), 1 s silence, each in its own loop.
#pragma once
#pragma comment(lib, "gdi32.lib")
#pragma comment(lib, "msimg32.lib")
#include <cstdio>
#include <ctime>

struct ChartSetup {
    std::string format = "1080i50";
    std::string title, subtitle, feed, program;
    std::string speech;   // WAV file of the announcement, empty: tone only
    std::string track[16]; // WAV files for channels 3-16 (index 2-15), empty: silent
};

class ChartInput : public MediaInput {
    static constexpr int W = 1920, H = 1080, Channels = 16, Phases = 400;
    static constexpr int StripX = 24, StripY = 596, StripW = 1872, StripH = 36;
    static constexpr int ClockTop = 824, ClockSize = 140, DateTop = ClockTop + 140, DateSize = 42;
    static constexpr uint32_t Ground = 0x111111, LowGround = 0x0b0b0b;
    int rateN = 25, rateD = 1;
    bool interlaced = true;
    std::string formatName;
    // GDI canvas, BGRA top-down
    HDC dc = nullptr;
    HBITMAP bmp = nullptr, oldBmp = nullptr;
    uint32_t* canvas = nullptr;
    std::vector<uint8_t> master;                 // the static picture, UYVY
    std::vector<std::vector<uint8_t>> strip;     // one UYVY row per phase
    std::vector<int> inset;                      // rounded corners of the strip, per row (even)
    std::vector<uint8_t> glyph[11];              // 0-9 and ':' as UYVY cells
    int cellW[11] = {}, cellH = ClockSize, clockX = 0;
    std::string dateShown;
    InputPacket video, audio;
    int64_t frameNo = 0;
    bool audioNext = false;
    std::vector<float> speech;   // the announcement at 48 kHz, mono
    std::vector<float> track[Channels]; // channels 3-16 (index 2-15): "This is track N" at 48 kHz
    std::chrono::steady_clock::time_point start = std::chrono::steady_clock::now();
    std::chrono::system_clock::time_point wallStart = std::chrono::system_clock::now();

    static std::wstring wide(const std::string& s) {
        if (s.empty()) return {};
        int n = MultiByteToWideChar(CP_UTF8, 0, s.data(), int(s.size()), nullptr, 0);
        std::wstring w(size_t(n), L'\0');
        MultiByteToWideChar(CP_UTF8, 0, s.data(), int(s.size()), w.data(), n);
        return w;
    }
    static COLORREF rgb(uint32_t c) { return RGB((c >> 16) & 255, (c >> 8) & 255, c & 255); }
    void fill(int x, int y, int w, int h, uint32_t c) {
        RECT r{x, y, x + w, y + h};
        HBRUSH b = CreateSolidBrush(rgb(c));
        FillRect(dc, &r, b);
        DeleteObject(b);
    }
    static HFONT font(int size, bool semibold) {
        return CreateFontW(-size, 0, 0, 0, semibold ? FW_SEMIBOLD : FW_NORMAL, FALSE, FALSE, FALSE, DEFAULT_CHARSET, OUT_TT_PRECIS,
                           CLIP_DEFAULT_PRECIS, ANTIALIASED_QUALITY, DEFAULT_PITCH, L"Segoe UI");
    }
    // A font of `size` px, made smaller (down to `least`) until `text` is at most `width` px wide; its line height comes back.
    HFONT fitted(const std::wstring& text, int size, int least, int width, bool semibold, int& lineH) {
        HFONT f = nullptr;
        for (;; --size) {
            if (f) DeleteObject(f);
            f = font(size, semibold);
            HGDIOBJ old = SelectObject(dc, f);
            SIZE ext{};
            GetTextExtentPoint32W(dc, text.c_str(), int(text.size()), &ext);
            TEXTMETRICW tm{};
            GetTextMetricsW(dc, &tm);
            SelectObject(dc, old);
            lineH = tm.tmHeight + tm.tmExternalLeading;
            if (ext.cx <= width || size <= least) return f;
        }
    }
    // one line centred in the box x0..x1, top..top+lineH
    void line(const std::wstring& text, HFONT f, uint32_t colour, int x0, int x1, int top, int lineH) {
        HGDIOBJ old = SelectObject(dc, f);
        SetTextColor(dc, rgb(colour));
        RECT r{x0, top, x1, top + lineH};
        DrawTextW(dc, text.c_str(), int(text.size()), &r, DT_CENTER | DT_VCENTER | DT_SINGLELINE | DT_NOPREFIX | DT_NOCLIP);
        SelectObject(dc, old);
    }
    // a semi-bold line in the 10-90 % band; `bottom` is the lower edge of its line box
    void fittedLine(const std::string& utf8, int size, int bottom, uint32_t colour) {
        auto text = wide(utf8);
        if (text.empty()) return;
        int lineH = 0;
        HFONT f = fitted(text, size, 20, 1728 - 192, true, lineH);
        line(text, f, colour, 192, 1728, bottom - lineH, lineH);
        DeleteObject(f);
    }
    // white semi-bold text with a black outline in the right-hand column (centre 1800, 200 px)
    int outlined(const std::string& utf8, int top) {
        auto text = wide(utf8);
        int lineH = 0;
        HFONT f = fitted(text.empty() ? L" " : text, 32, 14, 194, true, lineH);
        if (!text.empty()) {
            static const int offsets[4][2] = {{-1, -1}, {1, -1}, {-1, 1}, {1, 1}};
            for (auto& o : offsets) line(text, f, 0x000000, 1700 + o[0], 1900 + o[0], top + o[1], lineH);
            line(text, f, 0xffffff, 1700, 1900, top, lineH);
        }
        DeleteObject(f);
        return lineH;
    }

    // BT.709, limited range, one pair of pixels
    static void toUyvy(uint32_t a, uint32_t b, uint8_t* out) {
        auto y = [](uint32_t c) { return 0.2126 * ((c >> 16) & 255) + 0.7152 * ((c >> 8) & 255) + 0.0722 * (c & 255); };
        double ya = y(a), yb = y(b);
        double r = (((a >> 16) & 255) + ((b >> 16) & 255)) / 2.0, bl = ((a & 255) + (b & 255)) / 2.0, ym = (ya + yb) / 2;
        auto clamp = [](double v) { return uint8_t(std::clamp(int(std::lround(v)), 0, 255)); };
        out[0] = clamp(128 + (bl - ym) / 1.8556 * 224 / 255);
        out[1] = clamp(16 + ya * 219 / 255);
        out[2] = clamp(128 + (r - ym) / 1.5748 * 224 / 255);
        out[3] = clamp(16 + yb * 219 / 255);
    }
    void convert(int x, int y, int w, int h, uint8_t* dst, int dstStride) {   // canvas rect -> UYVY (x, w even)
        for (int row = 0; row < h; ++row) {
            const uint32_t* s = canvas + size_t(y + row) * W + x;
            uint8_t* d = dst + size_t(row) * dstStride;
            for (int i = 0; i < w; i += 2) toUyvy(s[i], s[i + 1], d + i * 2);
        }
    }

    void drawStatic(const ChartSetup& c) {
        fill(0, 0, W, H, Ground);
        static const uint32_t bars[7] = {0xffffff, 0xffff00, 0x00ffff, 0x00ff00, 0xff00ff, 0xff0000, 0x0000ff};
        for (int i = 0; i < 7; ++i) fill(i * 240, 0, 240, 486, bars[i]);
        // grey ramp, black to white, rounded corners, 1 px line on top
        HRGN ramp = CreateRoundRectRgn(24, 502, 24 + 1872 + 1, 502 + 84 + 1, 16, 16);
        SelectClipRgn(dc, ramp);
        TRIVERTEX v[2] = {{24, 502, 0, 0, 0, 0}, {24 + 1872, 502 + 84, 0xff00, 0xff00, 0xff00, 0}};
        GRADIENT_RECT gr{0, 1};
        GradientFill(dc, v, 2, &gr, 1, GRADIENT_FILL_RECT_H);
        fill(24, 502, 1872, 1, 0x222222);
        SelectClipRgn(dc, nullptr);
        DeleteObject(ramp);
        // outline of the moving strip
        HPEN pen = CreatePen(PS_SOLID, 1, rgb(0x333333));
        HGDIOBJ oldPen = SelectObject(dc, pen), oldBrush = SelectObject(dc, GetStockObject(NULL_BRUSH));
        RoundRect(dc, StripX - 1, StripY - 1, StripX + StripW + 1, StripY + StripH + 1, 14, 14);
        SelectObject(dc, oldPen);
        SelectObject(dc, oldBrush);
        DeleteObject(pen);
        // lower box
        fill(0, 648, W, H - 648, LowGround);
        fill(0, 648, W, 1, 0x222222);
        SetBkMode(dc, TRANSPARENT);
        fittedLine(c.title, 80, 730, 0xe6e6e6);
        fittedLine(c.subtitle, 52, 810, 0xd4d4d4);
        int lineH = outlined(c.feed, 30);
        outlined(c.program, 30 + lineH + 12);
    }

    // the date line, redrawn in the canvas and taken into the master when the day changes
    void drawDate(const std::tm& t) {
        char buf[64];
        std::strftime(buf, sizeof buf, "%A, %B %#d, %Y", &t);
        if (dateShown == buf) return;
        dateShown = buf;
        fill(0, DateTop - 2, W, 64, LowGround);
        HFONT f = font(DateSize, false);
        TEXTMETRICW tm{};
        HGDIOBJ old = SelectObject(dc, f);
        GetTextMetricsW(dc, &tm);
        SelectObject(dc, old);
        line(wide(dateShown), f, 0xd0d0d0, 0, W, DateTop, tm.tmHeight + tm.tmExternalLeading);
        DeleteObject(f);
        convert(0, DateTop - 2, W, 64, master.data() + size_t(DateTop - 2) * W * 2, W * 2);
    }

    void prepareClock() {
        HFONT f = font(ClockSize, false);
        HGDIOBJ old = SelectObject(dc, f);
        TEXTMETRICW tm{};
        GetTextMetricsW(dc, &tm);
        int digitW = 0;
        for (wchar_t d = L'0'; d <= L'9'; ++d) { SIZE s{}; GetTextExtentPoint32W(dc, &d, 1, &s); digitW = std::max(digitW, int(s.cx)); }
        SIZE colon{};
        GetTextExtentPoint32W(dc, L":", 1, &colon);
        SelectObject(dc, old);
        for (int i = 0; i < 11; ++i) {
            int w = (i < 10 ? digitW : int(colon.cx)) + 2;   // all digits as wide as the widest: the clock never jumps
            w += w & 1;   // even: UYVY pairs two pixels
            cellW[i] = w;
        }
        const int total = 6 * cellW[0] + 2 * cellW[10];
        clockX = ((W - total) / 2) & ~1;
        // each glyph drawn on the lower ground at the clock's place, then converted
        for (int i = 0; i < 11; ++i) {
            wchar_t ch = i < 10 ? wchar_t(L'0' + i) : L':';
            fill(0, ClockTop, cellW[i], cellH, LowGround);
            line(std::wstring(1, ch), f, 0xe6e6e6, 0, cellW[i], ClockTop + (cellH - (tm.tmHeight + tm.tmExternalLeading)) / 2, tm.tmHeight + tm.tmExternalLeading);
            glyph[i].resize(size_t(cellW[i]) * 2 * cellH);
            convert(0, ClockTop, cellW[i], cellH, glyph[i].data(), cellW[i] * 2);
        }
        fill(0, ClockTop, W, cellH, LowGround);
        DeleteObject(f);
    }

    // 400 phases of the strip: the 8-colour gradient turned in hue (the CSS hue-rotate matrix), as in ID4
    void prepareStrip() {
        static const double stops[8][3] = {{255, 255, 255}, {255, 255, 0}, {0, 255, 255}, {0, 255, 0}, {255, 0, 255}, {255, 0, 0}, {0, 0, 255}, {0, 0, 0}};
        std::vector<uint32_t> row(StripW);
        strip.assign(Phases, std::vector<uint8_t>(size_t(StripW) * 2));
        for (int p = 0; p < Phases; ++p) {
            double a = p * 2 * 3.14159265358979 / Phases, c = std::cos(a), s = std::sin(a);
            const double m[9] = {0.213 + 0.787 * c - 0.213 * s, 0.715 - 0.715 * c - 0.715 * s, 0.072 - 0.072 * c + 0.928 * s,
                                 0.213 - 0.213 * c + 0.143 * s, 0.715 + 0.285 * c + 0.140 * s, 0.072 - 0.072 * c - 0.283 * s,
                                 0.213 - 0.213 * c - 0.787 * s, 0.715 - 0.715 * c + 0.715 * s, 0.072 + 0.928 * c + 0.072 * s};
            for (int x = 0; x < StripW; ++x) {
                double t = (x + 0.5) / StripW * 7.0;
                int i = std::min(int(t), 6);
                double f = t - i, rgbv[3];
                for (int k = 0; k < 3; ++k) rgbv[k] = stops[i][k] + (stops[i + 1][k] - stops[i][k]) * f;
                auto cl = [](double v) { return uint32_t(std::clamp(int(std::lround(v)), 0, 255)); };
                row[x] = (cl(m[0] * rgbv[0] + m[1] * rgbv[1] + m[2] * rgbv[2]) << 16) | (cl(m[3] * rgbv[0] + m[4] * rgbv[1] + m[5] * rgbv[2]) << 8) |
                         cl(m[6] * rgbv[0] + m[7] * rgbv[1] + m[8] * rgbv[2]);
            }
            for (int x = 0; x < StripW; x += 2) toUyvy(row[x], row[x + 1], strip[p].data() + x * 2);
        }
        // rounded corners (radius 6): rows near the top and bottom start further in
        inset.assign(StripH, 0);
        const double R = 6;
        for (int r = 0; r < StripH; ++r) {
            double dy = std::min(r, StripH - 1 - r) + 0.5;
            if (dy < R) inset[r] = (int(std::ceil(R - std::sqrt(R * R - (R - dy) * (R - dy)))) + 1) & ~1;
        }
    }

public:
    explicit ChartInput(const ChartSetup& c) {
        struct F { const char* name; int n, d; bool i; };
        static const F formats[] = {{"1080i50", 25, 1, true}, {"1080p50", 50, 1, false}, {"1080i59.94", 30000, 1001, true},
                                    {"1080p59.94", 60000, 1001, false}, {"1080i60", 30, 1, true}, {"1080p60", 60, 1, false}};
        bool found = false;
        for (auto& f : formats) if (c.format == f.name) { rateN = f.n; rateD = f.d; interlaced = f.i; found = true; }
        if (!found) throw std::runtime_error("unknown test chart format " + c.format);
        formatName = c.format;
        dc = CreateCompatibleDC(nullptr);
        BITMAPINFO bi{};
        bi.bmiHeader.biSize = sizeof bi.bmiHeader;
        bi.bmiHeader.biWidth = W;
        bi.bmiHeader.biHeight = -H;   // top-down
        bi.bmiHeader.biPlanes = 1;
        bi.bmiHeader.biBitCount = 32;
        bi.bmiHeader.biCompression = BI_RGB;
        void* bits = nullptr;
        bmp = CreateDIBSection(dc, &bi, DIB_RGB_COLORS, &bits, nullptr, 0);
        if (!dc || !bmp) throw std::runtime_error("test chart: no drawing surface");
        canvas = static_cast<uint32_t*>(bits);
        oldBmp = static_cast<HBITMAP>(SelectObject(dc, bmp));
        SetBkMode(dc, TRANSPARENT);
        prepareStrip();
        prepareClock();
        drawStatic(c);
        GdiFlush();
        master.resize(size_t(W) * 2 * H);
        convert(0, 0, W, H, master.data(), W * 2);
        if (!c.speech.empty()) speech = loadWav(c.speech);
        for (int ch = 2; ch < Channels; ++ch)
            if (!c.track[ch].empty()) track[ch] = loadWav(c.track[ch]);
        std::cerr << "CHART_INPUT " << formatName << " speech " << double(speech.size()) / 48000.0 << " s\n";
    }
    ~ChartInput() {
        if (dc) { if (oldBmp) SelectObject(dc, oldBmp); DeleteDC(dc); }
        if (bmp) DeleteObject(bmp);
    }
    std::string name() const override { return "Test chart " + formatName; }

    // A spoken clip (announcement, track voice): RIFF/WAVE, 16-bit PCM (Piper: mono 22050 Hz), mixed to mono,
    // resampled to 48 kHz (linear), peak brought to -6 dBFS. A file that cannot be read gives an empty clip.
    static std::vector<float> loadWav(const std::string& path) {
        std::vector<float> speech;
        FILE* fp = nullptr;
        if (_wfopen_s(&fp, wide(path).c_str(), L"rb") != 0 || !fp) { std::cerr << "CHART speech file not found\n"; return {}; }
        std::vector<uint8_t> b;
        std::vector<uint8_t> chunk(65536);
        for (size_t n; (n = fread(chunk.data(), 1, chunk.size(), fp)) > 0;) b.insert(b.end(), chunk.begin(), chunk.begin() + ptrdiff_t(n));
        fclose(fp);
        auto u32 = [&](size_t o) { return uint32_t(b[o]) | uint32_t(b[o + 1]) << 8 | uint32_t(b[o + 2]) << 16 | uint32_t(b[o + 3]) << 24; };
        auto u16 = [&](size_t o) { return uint16_t(b[o] | b[o + 1] << 8); };
        if (b.size() < 12 || std::memcmp(b.data(), "RIFF", 4) || std::memcmp(b.data() + 8, "WAVE", 4)) { std::cerr << "CHART speech: not a WAV file\n"; return {}; }
        int channels = 0, rate = 0, bits = 0;
        size_t data = 0, dataLen = 0;
        for (size_t o = 12; o + 8 <= b.size();) {
            const size_t len = u32(o + 4), body = o + 8, avail = std::min(len, b.size() - body);
            if (!std::memcmp(b.data() + o, "fmt ", 4) && avail >= 16) {
                if (u16(body) != 1) { std::cerr << "CHART speech: not PCM\n"; return {}; }
                channels = u16(body + 2); rate = int(u32(body + 4)); bits = u16(body + 14);
            } else if (!std::memcmp(b.data() + o, "data", 4)) {
                data = body; dataLen = avail;
            }
            o = body + len + (len & 1);
        }
        if (!data || channels < 1 || bits != 16 || rate < 8000) { std::cerr << "CHART speech: unsupported WAV\n"; return {}; }
        const size_t frames = dataLen / (2 * size_t(channels));
        if (frames < 2) return {};
        std::vector<float> mono(frames);
        for (size_t f = 0; f < frames; ++f) {
            float sum = 0;
            for (int ch = 0; ch < channels; ++ch) sum += float(int16_t(u16(data + (f * size_t(channels) + size_t(ch)) * 2))) / 32768.f;
            mono[f] = sum / float(channels);
        }
        const size_t out = size_t(double(frames) * 48000.0 / rate);
        speech.resize(out);
        float peak = 0;
        for (size_t k = 0; k < out; ++k) {
            const double t = double(k) * rate / 48000.0;
            const size_t i = std::min(size_t(t), frames - 2);
            const float a = float(t - double(i));
            speech[k] = mono[i] * (1 - a) + mono[i + 1] * a;
            peak = std::max(peak, std::fabs(speech[k]));
        }
        if (peak > 0) for (auto& v : speech) v *= 0.5f / peak;   // -6 dBFS
        return speech;
    }
    InputTraffic traffic() override { return {}; }

    OMTMediaFrame* read(int) override {
        auto sampleAt = [&](int64_t k) { return int64_t(48000) * rateD * k / rateN; };
        if (audioNext) {
            audioNext = false;
            const int64_t k = frameNo - 1, first = sampleAt(k);
            const int count = int(sampleAt(k + 1) - first);
            auto& f = audio.frame;
            f = {};
            f.Type = OMTFrameType_Audio; f.Codec = OMTCodec_FPA1; f.SampleRate = 48000; f.Channels = Channels; f.SamplesPerChannel = count;
            f.Timestamp = k * 10000000LL * rateD / rateN;
            audio.audio.assign(size_t(count) * Channels, 0.f);
            const float amp = 0.12589254f;   // -18 dBFS
            const int64_t lead = speech.empty() ? 0 : int64_t(speech.size()) + 48000;   // announcement + 1 s
            for (int i = 0; i < count; ++i) {
                const int64_t n = first + i;
                const int64_t pos = n % (lead + 8 * 48000);
                if (pos < lead) {
                    if (pos < int64_t(speech.size())) audio.audio[i] = audio.audio[size_t(count) + i] = speech[size_t(pos)];
                    continue;
                }
                const int64_t inLoop = pos - lead;
                const bool left = inLoop < 5 * 48000, right = inLoop < 3 * 48000 || (inLoop >= 5 * 48000 && inLoop < 7 * 48000);
                const float v = amp * float(std::sin(2 * 3.14159265358979 * double(n % 48) / 48.0));   // 1 kHz: 48 samples
                if (left) audio.audio[i] = v;
                if (right) audio.audio[size_t(count) + i] = v;
            }
            // channels 3-16: "This is track N", 1 s silence, again (each its own loop)
            for (int ch = 2; ch < Channels; ++ch) {
                const auto& clip = track[ch];
                if (clip.empty()) continue;
                const int64_t loop = int64_t(clip.size()) + 48000;
                float* out = audio.audio.data() + size_t(ch) * size_t(count);
                for (int i = 0; i < count; ++i) {
                    const int64_t pos = (first + i) % loop;
                    if (pos < int64_t(clip.size())) out[i] = clip[size_t(pos)];
                }
            }
            f.DataLength = int(audio.audio.size() * 4);
            return audio.bind();
        }
        std::this_thread::sleep_until(start + std::chrono::microseconds(frameNo * 1000000LL * rateD / rateN));
        const double seconds = double(frameNo) * rateD / rateN;
        const auto wall = wallStart + std::chrono::microseconds(int64_t(seconds * 1e6));
        const std::time_t tt = std::chrono::system_clock::to_time_t(wall);
        std::tm local{};
        localtime_s(&local, &tt);
        drawDate(local);
        auto& f = video.frame;
        f = {};
        f.Type = OMTFrameType_Video; f.Codec = OMTCodec_UYVY; f.Width = W; f.Height = H; f.Stride = W * 2;
        f.FrameRateN = rateN; f.FrameRateD = rateD; f.ColorSpace = OMTColorSpace_BT709;
        f.Flags = interlaced ? OMTVideoFlags_Interlaced : OMTVideoFlags_None;
        f.Timestamp = frameNo * 10000000LL * rateD / rateN;
        video.video = master;
        uint8_t* pic = video.video.data();
        // the strip: the upper field (even lines) at the picture time, the lower field half a picture later
        const int phase = int(seconds / 8.0 * Phases) % Phases;
        const int phaseLower = int((seconds + (interlaced ? 0.5 * rateD / rateN : 0.0)) / 8.0 * Phases) % Phases;
        for (int r = 0; r < StripH; ++r) {
            const int y = StripY + r, in = inset[r];
            const auto& src = strip[(interlaced && (y & 1)) ? phaseLower : phase];
            std::memcpy(pic + size_t(y) * W * 2 + size_t(StripX + in) * 2, src.data() + size_t(in) * 2, size_t(StripW - 2 * in) * 2);
        }
        // the clock
        char text[9];
        std::snprintf(text, sizeof text, "%02d:%02d:%02d", local.tm_hour, local.tm_min, local.tm_sec);
        int x = clockX;
        for (const char* p = text; *p; ++p) {
            const int g = *p == ':' ? 10 : *p - '0';
            for (int row = 0; row < cellH; ++row)
                std::memcpy(pic + size_t(ClockTop + row) * W * 2 + size_t(x) * 2, glyph[g].data() + size_t(row) * cellW[g] * 2, size_t(cellW[g]) * 2);
            x += cellW[g];
        }
        f.DataLength = int(video.video.size());
        ++frameNo;
        audioNext = true;
        return video.bind();
    }
};
