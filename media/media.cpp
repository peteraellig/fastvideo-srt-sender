// FastVideo Sender media process.
//
//   sender-media.exe --version
//   sender-media.exe --list-sdi                     JSON list of DeckLink devices
//   sender-media.exe --list-omt                     JSON list of OMT sources ("HOST (name)"), takes up to 3 s
//   (same)       --list-ndi                     JSON list of NDI sources ("HOST (name)"), takes up to 3 s; error without NDI runtime
//   sender-media.exe --probe                        JSON: which encoders open, keep CBR, how many sessions
//   sender-media.exe --send --source sdi:1|"omt:HOST (name)"|chart [--chart-format 1080i50 --chart-title T --chart-subtitle S --chart-feed F --chart-program P --chart-speech WAV] --stream ch=1,enc=h264_nvenc,w=1920,h=1080,kbps=8000,audio=1 [--stream ...]
//
//   sender-media.exe --receive --decoder cuda,d3d11va,qsv,software [--out none|sdi:N|omt|ndi] [--omt-name NAME (also the NDI name)]
//       TS on stdin -> decode -> SDI or OMT output, preview JPEG (kind 2) + status (kind 3)
//
// --send writes framed packets to stdout (big endian):
//   "FVS1" kind:u8 channel:u8 reserved:u16 size:u32 payload
//   kind 1 = MPEG-TS bytes of tile <channel>, 2 = preview JPEG of the source, 3 = status JSON (once per second)
// Log lines go to stderr. The process ends when stdin is closed (the controller went away) or reads "quit".
//
// One process per SDI input: the port is opened once, every tile that sends this input gets its own
// worker thread (scale, encode, mux). Capture never waits for an encoder: a worker that falls behind drops
// its oldest picture, the others are not affected.

#define NOMINMAX
#include <windows.h>
#include <shellapi.h>
#pragma comment(lib, "shell32.lib")
#include <avrt.h>
#pragma comment(lib, "avrt.lib")
// 0.2.6: the picture threads are registered with the Windows multimedia scheduler as "Playback", so that a busy machine
// (vMix next to it) does not push them aside for long. Without the service the call fails and nothing changes.
struct MmThread{HANDLE h=nullptr;DWORD task=0;MmThread(){h=AvSetMmThreadCharacteristicsW(L"Playback",&task);}~MmThread(){if(h)AvRevertMmThreadCharacteristics(h);}
    MmThread(const MmThread&)=delete;MmThread& operator=(const MmThread&)=delete;};
#include <io.h>
#include <fcntl.h>
#include <algorithm>
#include <array>
#include <atomic>
#include <chrono>
#include <cmath>
#include <condition_variable>
#include <cstdint>
#include <cstring>
#include <deque>
#include <iostream>
#include <memory>
#include <mutex>
#include <optional>
#include <sstream>
#include <string>
#include <thread>
#include <vector>

extern "C" {
#include <libavcodec/avcodec.h>
#include <libavformat/avformat.h>
#include <libavutil/opt.h>
#include <libavutil/imgutils.h>
#include <libavutil/hwcontext.h>
#include <libavutil/channel_layout.h>
#include <libswscale/swscale.h>
}
#include "libomt.h"
#include "video_format.h"
#include "gpu_path.h"
#include "interlace_sei.h"
#include "source_clock.h"
#include "cpu_convert.h"
#include "crash_report.h"
#include "param_repeat.h"
#include "test_fault.h"

#ifndef SENDER_VERSION
#define SENDER_VERSION "0.0.0"
#endif

// ---- shared pieces the DeckLink input expects (same shape as in FastVideo Native) ----
struct InputPacket {
    OMTMediaFrame frame{};
    std::vector<uint8_t> video;
    std::vector<float> audio;
    std::shared_ptr<gpu::Slot> gpuSlot; // filled by the first tile that needs the picture on the GPU
    OMTMediaFrame* bind(){frame.Data=frame.Type==OMTFrameType_Video?static_cast<void*>(video.data()):static_cast<void*>(audio.data());return &frame;}
};
struct InputTraffic {uint64_t video=0,audio=0;};
class MediaInput {
public:
    virtual ~MediaInput()=default;
    virtual OMTMediaFrame* read(int timeout)=0;
    virtual InputTraffic traffic()=0;
    virtual std::string name()const{return {};}
    virtual void tally(int){} // 0 off, 1 preview, 2 program: for a source with a light of its own (NDI)
};
#include "sdi_input.h"
#include "omt_input.h"
#include "ndi_runtime.h"
#include "ndi_input.h"
#include "chart_input.h"

// ---- output pipe ----
static std::mutex outMutex;
static std::mutex logMutex;
// One log line at a time: several worker threads write to stderr.
#define LOG(x) do{std::ostringstream logLine_;logLine_<<x<<'\n';std::lock_guard logLock_(logMutex);std::cerr<<logLine_.str();std::cerr.flush();}while(0)
static std::atomic<bool> running{true};
// "key <ch>" on stdin (send mode): the receiving side asked for a key picture (keyreq.go); the tile of that channel
// encodes its next picture as a key picture.
static std::atomic<bool> keyRequest[65];
static std::atomic<int> tallyWanted{-1}; // "tally <0..2>" on stdin (nditally.go), -1 = none came yet
static void put32(uint8_t* p,uint32_t v){p[0]=uint8_t(v>>24);p[1]=uint8_t(v>>16);p[2]=uint8_t(v>>8);p[3]=uint8_t(v);}
static void emit(int kind,int channel,const void* data,size_t size){
    uint8_t head[12]={'F','V','S','1',uint8_t(kind),uint8_t(channel),0,0};put32(head+8,uint32_t(size));
    std::lock_guard lock(outMutex);
    std::cout.write((const char*)head,12);if(size)std::cout.write((const char*)data,std::streamsize(size));std::cout.flush();
    if(!std::cout)running=false;
}
static void emitJson(int kind,int channel,const std::string& s){emit(kind,channel,s.data(),s.size());}
static std::string averr(int n){char b[AV_ERROR_MAX_STRING_SIZE]{};av_strerror(n,b,sizeof b);return b;}
static std::string jsonStr(const std::string& s){return sdiJson(s);}

// ---- encoders ----
// refresh: intra refresh instead of a key picture every second (as FastVideo, commit 2e60d31). Every picture renews a
// stripe, the whole picture once per second, so there is no key picture that the tight 100 ms rate buffer has to squeeze
// (visible as a jolt every second, Peter 2026-12-03, 4K50). keySeconds: a full key picture every that many seconds;
// 0 = only when the encoder opens (standard: the 10 s key picture was still a visible jolt, Peter). Late receivers start
// at the recovery points, which carry the parameter sets (param_repeat.h). Hardware encoders only; the software
// encoders keep the 1 s key picture.
struct EncoderSpec {std::string name;int width,height,n,d,kbps;std::string preset="p4";AVBufferRef* gpuFrames=nullptr;bool cbr=true;bool refresh=false;int keySeconds=0;int bufferMs=100;};
// bufferMs: rate buffer (VBV). 100 ms squeezes every key picture, which pumps once per GOP; 1000 ms lets a key picture
// take the bits it needs (4K50 20 Mbit/s: 36.3 instead of 29.4 dB, Peter 2026-12-03). The cost: a key picture may
// take up to that long on a line that only carries the bitrate, so the SRT latency should cover it there.
// Not hevc_qsv (2026-12-03, laptop Intel driver): refused in the normal mode ("Function not implemented"); in the low
// power mode it opens, but every key picture after the first fails with "Invalid data" (planned or forced alike).
static bool refreshCapable(const std::string& n){return n=="h264_nvenc"||n=="hevc_nvenc"||n=="h264_qsv";}
static bool isNvenc(const std::string& n){return n.find("_nvenc")!=std::string::npos;}
static bool isQsv(const std::string& n){return n.find("_qsv")!=std::string::npos;}

// Opens a video encoder for strict CBR. Every option must be taken by the encoder: a leftover option means the
// encoder does not know it, and then CBR is not guaranteed, so that counts as a failure.
static AVCodecContext* openVideoEncoderOnce(const EncoderSpec& s,std::string& err){
    const AVCodec* codec=avcodec_find_encoder_by_name(s.name.c_str());
    if(!codec){err="encoder not in this FFmpeg build";return nullptr;}
    AVCodecContext* c=avcodec_alloc_context3(codec);
    const void* formats=nullptr;int count=0;AVPixelFormat pix=AV_PIX_FMT_YUV420P;
    if(avcodec_get_supported_config(c,codec,AV_CODEC_CONFIG_PIX_FORMAT,0,&formats,&count)>=0&&formats){
        auto list=(const AVPixelFormat*)formats;bool nv12=false,yuv=false;for(int i=0;i<count;++i){if(list[i]==AV_PIX_FMT_NV12)nv12=true;if(list[i]==AV_PIX_FMT_YUV420P)yuv=true;}
        pix=nv12?AV_PIX_FMT_NV12:(yuv?AV_PIX_FMT_YUV420P:list[0]);
    }
    if(s.gpuFrames){pix=AVPixelFormat(((AVHWFramesContext*)s.gpuFrames->data)->format);c->hw_frames_ctx=av_buffer_ref(s.gpuFrames);}
    c->width=s.width;c->height=s.height;c->pix_fmt=pix;c->time_base={s.d,s.n};c->framerate={s.n,s.d};
    int64_t rate=int64_t(s.kbps)*1000;c->bit_rate=rate;c->rc_max_rate=rate;c->rc_min_rate=s.cbr?rate:0;c->rc_buffer_size=int(rate*std::clamp(s.bufferMs,20,2000)/1000);
    c->gop_size=int(std::lround(double(s.n)/s.d))*(!s.refresh&&s.keySeconds>0?s.keySeconds:1);c->max_b_frames=0;
    // keySeconds -1: key picture only at the start and on request (endless GOP; Quick Sync takes at most 65535).
    if(!s.refresh&&s.keySeconds<0)c->gop_size=isNvenc(s.name)?-1:isQsv(s.name)?65535:(1<<30);c->thread_count=0;c->flags|=AV_CODEC_FLAG_LOW_DELAY;
    c->color_primaries=AVCOL_PRI_BT709;c->color_trc=AVCOL_TRC_BT709;c->colorspace=AVCOL_SPC_BT709;c->color_range=AVCOL_RANGE_MPEG;
    if(!s.cbr&&isQsv(s.name))c->rc_max_rate=rate*12/10; // QSV takes equal rates as CBR
    AVDictionary* o=nullptr;
    const bool refresh=s.refresh&&refreshCapable(s.name);const int fps=int(std::lround(double(s.n)/s.d));
    if(isNvenc(s.name)){av_dict_set(&o,"preset",s.preset.c_str(),0);av_dict_set(&o,"tune","ull",0);av_dict_set(&o,"rc",s.cbr?"cbr":"vbr",0);av_dict_set(&o,"zerolatency","1",0);av_dict_set(&o,"rc-lookahead","0",0);av_dict_set(&o,"forced-idr","1",0);av_dict_set(&o,"delay","0",0);
        // NVENC: with intra refresh gop_size is the refresh period (1 s) and the GOP is endless; key pictures are forced
        if(refresh)av_dict_set(&o,"intra-refresh","1",0);}
    // async_depth: 1 = every picture is finished before the next one comes (lowest latency). Above 1080p the Arc B580
    // needs 18-20 ms per H.264 picture (measured 2026-12-04 on .104, 4K50): waiting for each one drops pictures, two
    // in flight keep 50 fps with no drops for at most one picture more latency.
    else if(isQsv(s.name)){av_dict_set(&o,"preset","veryfast",0);av_dict_set(&o,"async_depth",int64_t(s.width)*s.height>1920*1088?"2":"1",0);if(s.name=="h264_qsv")av_dict_set(&o,"look_ahead","0",0);
        // Intel H.264: the recovery point marker lets a receiver start at a refreshed picture as with NVENC.
        if(!refresh&&s.keySeconds<0)av_dict_set(&o,"forced_idr","1",0); // a requested key picture must be an IDR
        if(refresh){av_dict_set(&o,"int_ref_type","vertical",0);av_dict_set_int(&o,"int_ref_cycle_size",fps,0);av_dict_set(&o,"recovery_point_sei","1",0);c->gop_size=s.keySeconds>0?fps*s.keySeconds:65535;}} // 65535 = largest Quick Sync GOP
    else if(s.name=="libopenh264"){av_dict_set(&o,"rc_mode","bitrate",0);av_dict_set(&o,"allow_skip_frames","0",0);}
    else if(s.name=="libkvazaar"){av_dict_set(&o,"kvazaar-params","preset=ultrafast",0);}
    int r=avcodec_open2(c,codec,&o);
    if(r>=0&&av_dict_count(o)>0){AVDictionaryEntry* e=av_dict_get(o,"",nullptr,AV_DICT_IGNORE_SUFFIX);err=std::string("encoder ignores option ")+(e?e->key:"?");av_dict_free(&o);avcodec_free_context(&c);return nullptr;}
    av_dict_free(&o);
    if(r<0){err=averr(r);avcodec_free_context(&c);return nullptr;}
    return c;
}

// An encoder that refuses the intra refresh options still sends, with the key picture every second.
static AVCodecContext* openVideoEncoder(const EncoderSpec& s,std::string& err){
    AVCodecContext* c=openVideoEncoderOnce(s,err);
    if(!c&&s.refresh&&refreshCapable(s.name)){LOG("INTRA_REFRESH_OFF "<<s.name<<": "<<err);EncoderSpec plain=s;plain.refresh=false;plain.keySeconds=1;c=openVideoEncoderOnce(plain,err);}
    return c;
}

// ---- MPEG-TS muxer writing into the pipe ----
class TsMux {
    AVFormatContext* fmt=nullptr;
    AVStream *vs=nullptr;std::vector<AVStream*> as;
    int ch;
public:
    std::atomic<uint64_t>* bytes;
    static int writeTs(void* opaque,const uint8_t* buf,int size){auto self=(TsMux*)opaque;emit(1,self->ch,buf,size_t(size));*self->bytes+=uint64_t(size);return size;}
    TsMux(int channel,std::atomic<uint64_t>* counter,AVCodecContext* video,const std::vector<AVCodecContext*>& audio,int64_t muxrate,int delayMs):ch(channel),bytes(counter){
        int r=avformat_alloc_output_context2(&fmt,nullptr,"mpegts",nullptr);if(r<0||!fmt)throw std::runtime_error("mpegts muxer: "+averr(r));
        constexpr int size=1316*4;auto buffer=(uint8_t*)av_malloc(size);
        fmt->pb=avio_alloc_context(buffer,size,1,this,nullptr,&TsMux::writeTs,nullptr);fmt->flags|=AVFMT_FLAG_CUSTOM_IO|AVFMT_FLAG_FLUSH_PACKETS;
        // Mux delay = rate buffer: DTS runs this far ahead of PCR. With 0 (as before, like the Bridge) a key picture that
        // fills a 1 s buffer left the CBR mux up to ~340 ms after its DTS, and vMix (plays by PCR) stuttered every key
        // picture, at 35 Mbit/s rhythmically (Peter 2026-12-03). Our receiver decodes at once, for it this changes nothing.
        fmt->max_delay=std::clamp(delayMs,0,2000)*1000;
        vs=avformat_new_stream(fmt,nullptr);avcodec_parameters_from_context(vs->codecpar,video);vs->time_base={1,90000};
        for(auto* a:audio){AVStream* s=avformat_new_stream(fmt,nullptr);avcodec_parameters_from_context(s->codecpar,a);s->time_base={1,90000};as.push_back(s);}
        AVDictionary* o=nullptr;av_dict_set(&o,"mpegts_flags","resend_headers",0);av_dict_set(&o,"flush_packets","1",0);
        // True CBR on the wire: the muxer fills with null packets up to a fixed transport rate, so a black or still
        // picture does not make the stream smaller (encoders do not pad by themselves).
        if(muxrate>0)av_dict_set_int(&o,"muxrate",muxrate,0);
        // Low latency (0.2.11): the picture's PES carries its length, so a receiver hands it out with its last byte
        // instead of waiting for the next picture (20 ms at 50p). One sound frame per PES: sound is not held back
        // until several frames are collected.
        av_dict_set(&o,"omit_video_pes_length","0",0);av_dict_set(&o,"pes_payload_size","0",0);
        r=avformat_write_header(fmt,&o);av_dict_free(&o);if(r<0){close();throw std::runtime_error("mpegts header: "+averr(r));}
    }
    ~TsMux(){if(fmt){av_write_trailer(fmt);}close();}
    void close(){if(fmt){if(fmt->pb){av_freep(&fmt->pb->buffer);avio_context_free(&fmt->pb);}avformat_free_context(fmt);fmt=nullptr;}}
    // track -1 = picture, otherwise the sound track
    void write(AVPacket* p,AVRational from,int track){
        AVStream* st=track<0?vs:track<int(as.size())?as[size_t(track)]:nullptr;if(!st)return;p->stream_index=st->index;av_packet_rescale_ts(p,from,st->time_base);
        // Written at once, not interleaved: interleaving held every picture until sound of the same time had arrived
        // (33 ms, measured 2026-12-13).
        // A sound frame is flushed out too: the muxer would keep it until the next one comes (21 ms late).
        int r=av_write_frame(fmt,p);if(r>=0&&track>=0)r=av_write_frame(fmt,nullptr);if(r<0)LOG("MUX_ERROR ch="<<ch<<" "<<averr(r));
    }
};

// After a reset of the graphics driver the device is gone for good in this process: the tiles went on over the slow CPU
// path without anybody noticing. The process ends instead, at once (tidying up a lost device may hang), and the
// controller starts a new one on the working driver (0.2.13).
static void endIfGpuLost(){
    const HRESULT r=fault::due("gpulost")?DXGI_ERROR_DEVICE_REMOVED:gpu::Device::lost();if(r==S_OK)return;
    char code[16];std::snprintf(code,sizeof code,"0x%08lx",(unsigned long)r);
    LOG("ERROR the graphics driver was reset (device lost, "<<code<<"): the media process starts anew");
    TerminateProcess(GetCurrentProcess(),3);
}

// ---- one tile: scale, encode, mux ----
struct TileConfig {int ch=1;std::string enc="h264_nvenc";int width=0,height=0,kbps=8000;std::vector<std::pair<int,int>> tracks{{0,1}};int audioKbps=192; // each track: left and right input channel (0-based)
    std::string preset="p4";bool cbr=true;bool refresh=false;int keySeconds=0;int bufferMs=100;};
using Shared=std::shared_ptr<const InputPacket>;

class TileWorker {
    TileConfig cfg;
    std::mutex m;std::condition_variable cv;std::deque<Shared> q;bool stop=false;
    std::thread thread;
    // current encoder state
    struct Key{int w=0,h=0,n=0,d=0;bool i=false;bool operator==(const Key&)const=default;} key;
    AVCodecContext *venc=nullptr;AVFrame *vf=nullptr;AVPacket* pkt=nullptr;
    std::unique_ptr<cpuc::Scaler> cpuScaler;bool cpuSameSize=false; // CPU path (Quick Sync, software)
    struct Track{AVCodecContext* enc=nullptr;AVFrame* frame=nullptr;std::vector<float> left,right;};std::vector<Track> sound;std::unique_ptr<ilace::Marker> interlaceMark;
    std::unique_ptr<TsMux> mux;std::atomic<int> outW{0},outH{0};bool fieldMode=false;
    std::unique_ptr<gpu::Scaler> scaler;bool gpuBroken=false; // GPU path (NVENC, Quick Sync); broken = it failed once, stay on the CPU
    std::atomic<bool> ready{false}; // encoder open: from now on a skipped picture counts as dropped
    std::unique_ptr<prep::Repeater> repeater; // intra refresh: parameter sets again at every recovery point
    int64_t pictureNo=0,keyEvery=0; // NVENC intra refresh: every keyEvery-th picture is forced to a key picture
    int64_t lastPts=INT64_MIN;srcclock::SourceClock clock;srcclock::SoundFollower follow; // see source_clock.h
    int64_t audioPts=AV_NOPTS_VALUE,audioNextTs=0,audioShift=0; // in samples on the stream's time line
public:
    std::atomic<uint64_t> frames{0},dropped{0},bytes{0},encodeUs{0},prepareUs{0},encodeCount{0};
    std::atomic<bool> onGpu{false};
    std::string error;std::mutex errMutex;
    explicit TileWorker(TileConfig c):cfg(std::move(c)){pkt=av_packet_alloc();thread=std::thread([this]{run();});}
    ~TileWorker(){{std::lock_guard l(m);stop=true;}cv.notify_all();thread.join();closeAll();av_packet_free(&pkt);}
    const TileConfig& config()const{return cfg;}
    void push(const Shared& p){
        std::lock_guard l(m);
        if(p->frame.Type==OMTFrameType_Video){int videos=0;for(auto& e:q)if(e->frame.Type==OMTFrameType_Video)++videos;
            if(videos>=2){for(auto it=q.begin();it!=q.end();++it)if((*it)->frame.Type==OMTFrameType_Video){q.erase(it);if(ready)++dropped;break;}}}
        else if(cfg.tracks.empty())return;
        if(q.size()>200)q.pop_front();
        q.push_back(p);cv.notify_one();
    }
    std::string lastError(){std::lock_guard l(errMutex);return error;}
    std::string outName()const{int w=outW,h=outH;return w?std::to_string(w)+"x"+std::to_string(h):"";}
private:
    void setError(const std::string& e){std::lock_guard l(errMutex);if(error!=e)LOG("TILE_ERROR ch="<<cfg.ch<<" "<<e);error=e;}
    void closeAll(){ready=false;mux.reset();if(venc)avcodec_free_context(&venc);for(auto& t:sound){avcodec_free_context(&t.enc);av_frame_free(&t.frame);}sound.clear();interlaceMark.reset();cpuScaler.reset();cpuSameSize=false;scaler.reset();onGpu=false;av_frame_free(&vf);key={};outW=outH=0;lastPts=INT64_MIN;follow.reset();audioPts=AV_NOPTS_VALUE;audioShift=0;}
    void run(){
        MmThread mm;
        for(;;){Shared p;{std::unique_lock l(m);cv.wait(l,[this]{return stop||!q.empty();});if(stop)return;p=std::move(q.front());q.pop_front();}
            try{if(p->frame.Type==OMTFrameType_Video)video(*p);else audio(*p);}
            catch(const std::exception& e){endIfGpuLost();setError(e.what());closeAll();std::this_thread::sleep_for(std::chrono::milliseconds(500));}
        }
    }
    void open(const OMTMediaFrame& f){
        closeAll();key={f.Width,f.Height,f.FrameRateN,f.FrameRateD,bool(f.Flags&OMTVideoFlags_Interlaced)};
        outW=(cfg.width>0?std::min(cfg.width,f.Width):f.Width)&~1;outH=(cfg.height>0?std::min(cfg.height,f.Height):f.Height)&~1;
        // Interlaced source at a lower resolution: use the first field only (no comb in the smaller picture).
        // At full size the woven frames are kept as they are.
        fieldMode=key.i&&outH!=f.Height;
        std::string err;
        EncoderSpec spec{cfg.enc,outW,outH,f.FrameRateN,f.FrameRateD,cfg.kbps,cfg.preset};spec.cbr=cfg.cbr;spec.refresh=cfg.refresh;spec.keySeconds=cfg.keySeconds;spec.bufferMs=cfg.bufferMs;
        repeater.reset();if(cfg.refresh&&refreshCapable(cfg.enc))repeater=std::make_unique<prep::Repeater>(cfg.enc.rfind("hevc",0)==0,cfg.enc=="h264_qsv"?std::max(1,int(std::lround(double(f.FrameRateN)/f.FrameRateD))):0);
        pictureNo=0;keyEvery=isNvenc(cfg.enc)&&cfg.refresh&&refreshCapable(cfg.enc)?std::max(1,int(std::lround(double(f.FrameRateN)/f.FrameRateD)))*cfg.keySeconds:0;
        if((isNvenc(cfg.enc)||isQsv(cfg.enc))&&!gpuBroken){
            try{
                scaler=std::make_unique<gpu::Scaler>(gpu::Device::get(isQsv(cfg.enc)?gpu::Vendor::intel:gpu::Vendor::nvidia),f.Width,f.Height,fieldMode,key.i&&!fieldMode,outW,outH);
                spec.gpuFrames=scaler->frames;venc=openVideoEncoder(spec,err);
                if(!venc)throw std::runtime_error(err);
                onGpu=true;
            }catch(const std::exception& e){endIfGpuLost();LOG("GPU_PATH_OFF ch="<<cfg.ch<<" "<<e.what());scaler.reset();spec.gpuFrames=nullptr;gpuBroken=true;}
        }
        if(!venc){
            venc=openVideoEncoder(spec,err);
            if(!venc)throw std::runtime_error(cfg.enc+": "+err);
            const int sourceLines=fieldMode?f.Height/2:f.Height;
            cpuSameSize=outW==f.Width&&outH==sourceLines&&(venc->pix_fmt==AV_PIX_FMT_NV12||venc->pix_fmt==AV_PIX_FMT_YUV420P);
            if(!cpuSameSize)cpuScaler=std::make_unique<cpuc::Scaler>(f.Width,sourceLines,outW,outH,venc->pix_fmt);
            vf=av_frame_alloc();vf->format=venc->pix_fmt;vf->width=outW;vf->height=outH;if(av_frame_get_buffer(vf,0)<0)throw std::runtime_error("frame buffer");
        }
        std::vector<AVCodecContext*> soundEncoders;
        for(size_t k=0;k<cfg.tracks.size();++k){
            const AVCodec* a=avcodec_find_encoder_by_name("aac");Track t;t.enc=avcodec_alloc_context3(a);t.enc->sample_fmt=AV_SAMPLE_FMT_FLTP;t.enc->sample_rate=48000;
            av_channel_layout_default(&t.enc->ch_layout,2);t.enc->bit_rate=int64_t(cfg.audioKbps)*1000;t.enc->time_base={1,48000};
            sound.push_back(std::move(t));Track& s=sound.back();
            int r=avcodec_open2(s.enc,a,nullptr);if(r<0)throw std::runtime_error("aac: "+averr(r));
            s.frame=av_frame_alloc();s.frame->format=AV_SAMPLE_FMT_FLTP;s.frame->sample_rate=48000;av_channel_layout_default(&s.frame->ch_layout,2);s.frame->nb_samples=s.enc->frame_size;if(av_frame_get_buffer(s.frame,0)<0)throw std::runtime_error("audio buffer");
            soundEncoders.push_back(s.enc);
        }
        // Both fields kept: the stream has to say so (see interlace_sei.h).
        if(key.i&&!fieldMode)interlaceMark=std::make_unique<ilace::Marker>(venc->codec_id==AV_CODEC_ID_HEVC);
        // Transport rate: video + 12 % for TS/PES headers and the CBR window of the encoder, sound + 20 % (several
        // small PES streams carry more overhead). The pacer in Go uses the same formula.
        int64_t muxrate=cfg.cbr?int64_t(cfg.kbps)*1000*112/100+int64_t(sound.size())*cfg.audioKbps*1000*120/100:0; // 0 = no padding (VBR)
        mux=std::make_unique<TsMux>(cfg.ch,&bytes,venc,soundEncoders,muxrate,cfg.bufferMs);
        {std::lock_guard l(errMutex);error.clear();}
        ready=true;
        LOG("TILE_OPEN ch="<<cfg.ch<<" enc="<<cfg.enc<<" "<<outW<<"x"<<outH<<" "<<f.FrameRateN<<"/"<<f.FrameRateD<<(key.i?" interlaced":"")<<(fieldMode?" field":"")<<" kbps="<<cfg.kbps<<(onGpu?" path=gpu"+(isNvenc(cfg.enc)?" preset="+cfg.preset:" adapter="+scaler->device()->name):std::string(" path=cpu")));
    }
    void drain(AVCodecContext* c,int track){
        for(;;){int r=avcodec_receive_packet(c,pkt);if(r==AVERROR(EAGAIN)||r==AVERROR_EOF)return;if(r<0)throw std::runtime_error("encode: "+averr(r));
            if(track<0&&(interlaceMark||repeater)){
                std::vector<uint8_t> bytes;
                if(interlaceMark){const ilace::Bytes marked=interlaceMark->apply(pkt->data,size_t(pkt->size));bytes.assign(marked.begin(),marked.end());}
                else bytes.assign(pkt->data,pkt->data+pkt->size);
                if(repeater){std::vector<uint8_t> withSets;if(repeater->apply(bytes.data(),bytes.size(),withSets))bytes.swap(withSets);}
                AVPacket* m=av_packet_alloc();if(av_new_packet(m,int(bytes.size()))<0){av_packet_free(&m);throw std::runtime_error("packet memory");}
                std::memcpy(m->data,bytes.data(),bytes.size());av_packet_copy_props(m,pkt);mux->write(m,c->time_base,track);av_packet_free(&m);
            }else mux->write(pkt,c->time_base,track);
            av_packet_unref(pkt);}
    }
    int64_t sourceShift(const OMTMediaFrame& f){
        const bool picture=f.Type==OMTFrameType_Video;
        const int64_t s=clock.map(picture?0:1,f.Timestamp,picture?10000000LL*f.FrameRateD/f.FrameRateN:10000000LL*f.SamplesPerChannel/48000,std::chrono::duration_cast<std::chrono::nanoseconds>(std::chrono::steady_clock::now().time_since_epoch()).count()/100);
        if(clock.jumped)LOG("SOURCE_CLOCK ch="<<cfg.ch<<" jumped by "<<double(clock.jumped)/1e7<<" s ("<<(picture?"picture":"sound")<<"): the stream goes on");
        return s;}
    void video(const InputPacket& p){
        auto& f=p.frame;Key k{f.Width,f.Height,f.FrameRateN,f.FrameRateD,bool(f.Flags&OMTVideoFlags_Interlaced)};
        if(!venc||!(k==key))open(f);
        if(cfg.ch==1&&fault::due("encoder"))Sleep(INFINITE);
        auto t0=std::chrono::steady_clock::now();
        // A jump of the source clock is taken out by sourceShift; a small step back only moves this one picture.
        // Stamp and shift are rounded apart: the pictures stay on the grid of the source.
        const double perUnit=double(f.FrameRateN)/(double(f.FrameRateD)*1e7);
        int64_t pts=(int64_t)std::llround(double(f.Timestamp)*perUnit)+(int64_t)std::llround(double(sourceShift(f))*perUnit);
        if(lastPts!=INT64_MIN&&pts<=lastPts)pts=lastPts+1;
        lastPts=pts;
        std::unique_ptr<AVFrame,void(*)(AVFrame*)> hwFrame(nullptr,[](AVFrame* x){av_frame_free(&x);});
        AVFrame* picture=vf;
        if(scaler){
            std::shared_ptr<gpu::Picture> uploaded;
            {std::lock_guard l(p.gpuSlot->m);
             auto dev=scaler->device();
             if(!p.gpuSlot->picture)p.gpuSlot->picture=dev->upload(p.video.data(),f.Stride,f.Width,f.Height);
             uploaded=p.gpuSlot->picture->owner==dev.get()?p.gpuSlot->picture:dev->upload(p.video.data(),f.Stride,f.Width,f.Height);}
            hwFrame.reset(av_frame_alloc());scaler->convert(*uploaded,hwFrame.get());picture=hwFrame.get();
        }else{
            if(av_frame_make_writable(vf)<0)throw std::runtime_error("frame not writable");
            const int stride=fieldMode?f.Stride*2:f.Stride;
            if(cpuSameSize)cpuc::uyvyTo420(p.video.data(),stride,vf,key.i&&!fieldMode);
            else cpuScaler->scale(p.video.data(),stride,vf);
        }
        auto t1=std::chrono::steady_clock::now();
        picture->pts=pts;picture->pict_type=keyEvery>0&&pictureNo%keyEvery==0?AV_PICTURE_TYPE_I:AV_PICTURE_TYPE_NONE;++pictureNo;
        if(cfg.ch>=0&&cfg.ch<65&&keyRequest[cfg.ch].exchange(false)){picture->pict_type=AV_PICTURE_TYPE_I;LOG("KEY_REQUEST ch="<<cfg.ch);}
        int r=avcodec_send_frame(venc,picture);if(r<0)throw std::runtime_error("send frame: "+averr(r));drain(venc,-1);
        auto us=[](auto a,auto b){return uint64_t(std::chrono::duration_cast<std::chrono::microseconds>(b-a).count());};
        prepareUs+=us(t0,t1);encodeUs+=us(t0,std::chrono::steady_clock::now());++encodeCount;++frames;
    }
    void audio(const InputPacket& p){
        if(sound.empty()||!mux)return; // no video yet: nothing to sync to
        auto& f=p.frame;int n=f.SamplesPerChannel,channels=f.Channels;if(n<=0)return;
        int64_t ts=int64_t(std::llround(double(f.Timestamp+sourceShift(f))*48000/1e7))+audioShift;
        // Start, or a gap/jump of more than 100 ms: restart the audio clock at this packet. A jump back (the source set
        // its clock back, see video()) goes on where the stream stands: the muxer refuses every sound packet with an
        // earlier time, until the source clock is back where it was – on 2026-12-01 that took 8.5 minutes.
        if(audioPts==AV_NOPTS_VALUE||std::llabs(ts-audioNextTs)>4800){
            for(auto& t:sound){t.left.clear();t.right.clear();}
            if(audioPts!=AV_NOPTS_VALUE&&ts<audioNextTs){audioShift+=audioNextTs-ts;ts=audioNextTs;}
            audioPts=ts;follow.reset();}
        follow.packet(ts-(audioPts+int64_t(sound[0].left.size())));
        audioNextTs=ts+n;
        const float* data=p.audio.data();
        // A channel the input does not have stays silent.
        auto append=[&](std::vector<float>& to,int channel){if(channel<channels)to.insert(to.end(),data+size_t(channel)*n,data+size_t(channel)*n+n);else to.insert(to.end(),size_t(n),0.f);};
        for(size_t k=0;k<sound.size();++k){append(sound[k].left,cfg.tracks[k].first);append(sound[k].right,cfg.tracks[k].second);}
        const int fs=sound[0].enc->frame_size;
        while(int(sound[0].left.size())>=fs){
            const bool first=!follow.moved;audioPts+=follow.step();
            if(first&&follow.moved)LOG("SOUND_CLOCK ch="<<cfg.ch<<" sound and time stamps of the source drift apart: the stream follows the time stamps");
            for(size_t k=0;k<sound.size();++k){Track& t=sound[k];
                if(av_frame_make_writable(t.frame)<0)throw std::runtime_error("audio frame not writable");
                std::memcpy(t.frame->data[0],t.left.data(),size_t(fs)*4);std::memcpy(t.frame->data[1],t.right.data(),size_t(fs)*4);
                t.left.erase(t.left.begin(),t.left.begin()+fs);t.right.erase(t.right.begin(),t.right.begin()+fs);
                t.frame->pts=audioPts;int r=avcodec_send_frame(t.enc,t.frame);if(r<0)throw std::runtime_error("aac send: "+averr(r));drain(t.enc,int(k));}
            audioPts+=fs;
        }
    }
};

// ---- preview of the source: small JPEG, 12.5 per second ----
// Time between two preview pictures in ms, 0 = no preview. The controller sets it while the processes run through a
// small shared memory block (--preview-map NAME), so a change never interrupts a stream. Without it: 12.5 per second.
static const volatile LONG* previewShared=nullptr;
static int previewGapMs(){return previewShared?int(*previewShared):75;}
static void openPreviewControl(const std::string& name){
    HANDLE h=OpenFileMappingA(FILE_MAP_READ,FALSE,name.c_str());if(!h){std::cerr<<"preview control not found\n";return;}
    previewShared=(const volatile LONG*)MapViewOfFile(h,FILE_MAP_READ,0,0,sizeof(LONG));
}
// Picks only the points the small picture needs out of the UYVY input (2x2 average each), so the cost does not grow
// with the input size: no full-size scaling on the CPU, and nothing that makes the send tiles wait for the GPU.
static void shrinkUyvy(const uint8_t* src,int stride,int sw,int sh,AVFrame* f){
    static const auto lut=[]{std::array<std::array<uint8_t,256>,2> t{};for(int i=0;i<256;++i){ // video range -> JPEG full range
        t[0][i]=uint8_t(std::clamp((i-16)*255/219,0,255));t[1][i]=uint8_t(std::clamp((i-128)*255/224+128,0,255));}return t;}();
    const int W=f->width,H=f->height;
    for(int y=0;y<H;++y){
        int sy=int(int64_t(y)*sh/H),sy2=std::min(sh-1,sy+std::max(1,sh/H/2));
        const uint8_t* a=src+size_t(sy)*stride;const uint8_t* b=src+size_t(sy2)*stride;uint8_t* out=f->data[0]+size_t(y)*f->linesize[0];
        for(int x=0;x<W;++x){int sx=int(int64_t(x)*sw/W),sx2=std::min(sw-1,sx+std::max(1,sw/W/2));
            out[x]=lut[0][(a[sx*2+1]+a[sx2*2+1]+b[sx*2+1]+b[sx2*2+1]+2)/4];}
        if(!(y&1)){uint8_t* u=f->data[1]+size_t(y/2)*f->linesize[1];uint8_t* v=f->data[2]+size_t(y/2)*f->linesize[2];
            for(int x=0;x<W/2;++x){int sx=int(int64_t(x*2)*sw/W)&~1;u[x]=lut[1][(a[sx*2]+b[sx*2]+1)/2];v[x]=lut[1][(a[sx*2+2]+b[sx*2+2]+1)/2];}}
    }
}
// Sound level at the pace of the preview: highest level of each channel since the last preview picture. Sent as
// kind 4 (JSON list of dBFS, -100 = silent) right before every preview JPEG of a send process, so the interface moves
// the bars with the picture instead of once a second. 1.5 s without sound = empty list. (As FastVideo Receiver 0.1.15.)
static std::mutex fastMu;static float fastPeak[64]={};static int fastChannels=0;static int64_t fastSoundMs=-100000;
static int64_t steadyMs(){return int64_t(std::chrono::duration_cast<std::chrono::milliseconds>(std::chrono::steady_clock::now().time_since_epoch()).count());}
static void fastLevels(const float* blockPeak,int first,int count,int total){
    std::lock_guard l(fastMu);for(int c=0;c<count&&first+c<64;++c)fastPeak[first+c]=std::max(fastPeak[first+c],blockPeak[c]);
    fastChannels=std::min(total,64);fastSoundMs=steadyMs();}
static void emitFastLevels(){
    std::string s="[";{std::lock_guard l(fastMu);const int total=steadyMs()-fastSoundMs>1500?0:fastChannels;
        for(int c=0;c<total;++c){if(c)s+=',';s+=std::to_string(fastPeak[c]>0.00001f?std::lround(20*std::log10(fastPeak[c])):-100);}
        std::fill(std::begin(fastPeak),std::end(fastPeak),0.0f);}
    s+="]";emitJson(4,0,s);}
// A packet the decoder can start with after the backlog was thrown away: key flag of the TS (random access), else an
// IDR (H.264 NAL 5) or IRAP (HEVC 16-21) in the packet.
static bool startsClean(const AVPacket* p,AVCodecID codec){
    if(p->flags&AV_PKT_FLAG_KEY)return true;
    const uint8_t* b=p->data;const int n=p->size;
    for(int i=0;i+3<n;++i){if(b[i]||b[i+1]||b[i+2]!=1)continue;const uint8_t h=b[i+3];
        if(codec==AV_CODEC_ID_H264){if((h&0x1F)==5)return true;}
        else{const int t=(h>>1)&0x3F;if(t>=16&&t<=21)return true;}
        i+=3;}
    return false;}
class PreviewWorker {
    std::mutex m;std::condition_variable cv;Shared next;bool stop=false;std::thread thread;
    std::chrono::steady_clock::time_point last{};
public:
    PreviewWorker(){thread=std::thread([this]{run();});}
    ~PreviewWorker(){{std::lock_guard l(m);stop=true;}cv.notify_all();thread.join();}
    void offer(const Shared& p){const int gap=previewGapMs();if(gap<=0)return;auto now=std::chrono::steady_clock::now();if(now-last<std::chrono::milliseconds(gap))return;last=now;{std::lock_guard l(m);next=p;}cv.notify_one();}
private:
    void run(){
        SetThreadPriority(GetCurrentThread(),THREAD_PRIORITY_BELOW_NORMAL); // sending comes first
        AVCodecContext* c=nullptr;AVFrame* f=nullptr;AVPacket* pkt=av_packet_alloc();
        const int W=384,H=216;
        for(;;){Shared p;{std::unique_lock l(m);cv.wait(l,[this]{return stop||next;});if(stop)break;p=std::move(next);}
            auto& v=p->frame;bool inter=bool(v.Flags&OMTVideoFlags_Interlaced);
            if(!c){const AVCodec* codec=avcodec_find_encoder(AV_CODEC_ID_MJPEG);c=avcodec_alloc_context3(codec);c->width=W;c->height=H;c->pix_fmt=AV_PIX_FMT_YUVJ420P;c->time_base={2,25};c->flags|=AV_CODEC_FLAG_QSCALE;c->global_quality=FF_QP2LAMBDA*6;c->thread_count=1;
                if(avcodec_open2(c,codec,nullptr)<0){avcodec_free_context(&c);continue;}f=av_frame_alloc();f->format=c->pix_fmt;f->width=W;f->height=H;av_frame_get_buffer(f,0);}
            av_frame_make_writable(f);
            // interlaced: first field only (no comb)
            shrinkUyvy(p->video.data(),inter?v.Stride*2:v.Stride,v.Width,inter?v.Height/2:v.Height,f);f->pts++;
            if(avcodec_send_frame(c,f)<0)continue;while(avcodec_receive_packet(c,pkt)==0){emitFastLevels();emit(2,0,pkt->data,size_t(pkt->size));av_packet_unref(pkt);}
        }
        av_frame_free(&f);avcodec_free_context(&c);av_packet_free(&pkt);
    }
};

// ---- probe: what this PC can do ----
static void fillTestPicture(AVFrame* f,int frame){
    // Moving detail plus noise, so a CBR encoder really has to spend its bits.
    uint32_t seed=0x9e3779b9u*uint32_t(frame+1);
    for(int y=0;y<f->height;++y){uint8_t* row=f->data[0]+size_t(y)*f->linesize[0];for(int x=0;x<f->width;++x){seed=seed*1664525u+1013904223u;row[x]=uint8_t(16+((x+y+frame*6)&127)+(seed>>28));}}
    int planes=f->format==AV_PIX_FMT_NV12?2:3;
    for(int pl=1;pl<planes;++pl){int h=f->height/2;for(int y=0;y<h;++y)std::memset(f->data[pl]+size_t(y)*f->linesize[pl],128,size_t(f->linesize[pl]));}
}
struct ProbeResult {bool open=false,cbr=false;double kbps=0,encodeMs=0;std::string error;};
static ProbeResult probeEncoder(const std::string& name){
    ProbeResult r;const int W=1280,H=720,N=50,target=4000,count=150;std::string err;
    AVCodecContext* c=openVideoEncoder({name,W,H,N,1,target},err);if(!c){r.error=err;return r;}r.open=true;
    AVFrame* f=av_frame_alloc();f->format=c->pix_fmt;f->width=W;f->height=H;av_frame_get_buffer(f,0);AVPacket* p=av_packet_alloc();uint64_t bytes=0;double ms=0;
    try{for(int i=0;i<=count;++i){
        auto t0=std::chrono::steady_clock::now();int s;
        if(i<count){av_frame_make_writable(f);fillTestPicture(f,i);f->pts=i;s=avcodec_send_frame(c,f);}else s=avcodec_send_frame(c,nullptr);
        if(s<0)throw std::runtime_error("send: "+averr(s));
        for(;;){int g=avcodec_receive_packet(c,p);if(g==AVERROR(EAGAIN)||g==AVERROR_EOF)break;if(g<0)throw std::runtime_error("receive: "+averr(g));bytes+=uint64_t(p->size);av_packet_unref(p);}
        ms+=std::chrono::duration<double,std::milli>(std::chrono::steady_clock::now()-t0).count();
    }
    r.kbps=double(bytes)*8/(double(count)/N)/1000;r.encodeMs=ms/count;
    r.cbr=r.kbps>=target*0.85&&r.kbps<=target*1.15;if(!r.cbr)r.error="bitrate "+std::to_string(int(r.kbps))+" kbit/s instead of "+std::to_string(target)+" (not CBR)";
    }catch(const std::exception& e){r.error=e.what();r.open=false;}
    av_packet_free(&p);av_frame_free(&f);avcodec_free_context(&c);return r;
}
// How many encoders of this kind run at the same time (4 tiles + reserve; capped at 6).
static int probeSessions(const std::string& name){
    std::vector<AVCodecContext*> open;std::vector<AVFrame*> frames;AVPacket* p=av_packet_alloc();
    for(int i=0;i<6;++i){std::string err;auto c=openVideoEncoder({name,1280,720,50,1,4000},err);if(!c)break;
        AVFrame* f=av_frame_alloc();f->format=c->pix_fmt;f->width=1280;f->height=720;av_frame_get_buffer(f,0);fillTestPicture(f,0);f->pts=0;
        if(avcodec_send_frame(c,f)<0){av_frame_free(&f);avcodec_free_context(&c);break;}while(avcodec_receive_packet(c,p)==0)av_packet_unref(p);open.push_back(c);frames.push_back(f);}
    int n=int(open.size());for(auto& c:open)avcodec_free_context(&c);for(auto& f:frames)av_frame_free(&f);av_packet_free(&p);return n;
}
static void probe(){
    struct Item{const char* name;const char* codec;const char* backend;};
    const Item items[]={{"h264_nvenc","h264","nvidia"},{"hevc_nvenc","hevc","nvidia"},
        {"h264_qsv","h264","intel"},{"hevc_qsv","hevc","intel"},
        {"libopenh264","h264","software"},{"libkvazaar","hevc","software"}};
    std::ostringstream o;o<<"{\"version\":\""<<SENDER_VERSION<<"\",\"encoders\":[";bool first=true;
    for(auto& it:items){
        auto r=probeEncoder(it.name);int sessions=0;
        if(r.open&&r.cbr&&std::string(it.backend)!="software")sessions=probeSessions(it.name);
        if(!first)o<<',';first=false;
        o<<"{\"name\":\""<<it.name<<"\",\"codec\":\""<<it.codec<<"\",\"backend\":\""<<it.backend<<"\",\"open\":"<<(r.open?"true":"false")<<",\"cbr\":"<<(r.cbr?"true":"false")
         <<",\"kbps\":"<<int(r.kbps)<<",\"encode_ms\":"<<std::lround(r.encodeMs*10)/10.0<<",\"sessions\":"<<sessions<<",\"usable\":"<<((r.open&&r.cbr)?"true":"false")<<",\"error\":"<<jsonStr(r.error)<<'}';
        std::cerr<<"PROBE "<<it.name<<" open="<<r.open<<" cbr="<<r.cbr<<" kbps="<<int(r.kbps)<<" sessions="<<sessions<<" "<<r.error<<"\n";
    }
    o<<"],\"decoders\":[";first=true;
    struct Dev{const char* name;AVHWDeviceType type;};
    for(auto& d:{Dev{"cuda",AV_HWDEVICE_TYPE_CUDA},Dev{"d3d11va",AV_HWDEVICE_TYPE_D3D11VA},Dev{"qsv",AV_HWDEVICE_TYPE_QSV}}){
        AVBufferRef* ref=nullptr;int r=av_hwdevice_ctx_create(&ref,d.type,nullptr,nullptr,0);if(ref)av_buffer_unref(&ref);
        if(!first)o<<',';first=false;o<<"{\"name\":\""<<d.name<<"\",\"ok\":"<<(r>=0?"true":"false")<<'}';
    }
    o<<",{\"name\":\"software\",\"ok\":true}]}";
    std::cout<<o.str()<<"\n";
}

// ---- send ----
static TileConfig parseTile(const std::string& s){
    TileConfig t;std::stringstream ss(s);std::string kv;
    while(std::getline(ss,kv,',')){auto eq=kv.find('=');if(eq==std::string::npos)continue;auto k=kv.substr(0,eq),v=kv.substr(eq+1);
        if(k=="ch")t.ch=std::stoi(v);else if(k=="enc")t.enc=v;else if(k=="w")t.width=std::stoi(v);else if(k=="h")t.height=std::stoi(v);else if(k=="kbps")t.kbps=std::stoi(v);else if(k=="audio"){t.tracks.clear();std::stringstream list(v);std::string one;while(std::getline(list,one,'/')){auto colon=one.find(':');if(colon==std::string::npos)throw std::runtime_error("invalid audio track "+one);t.tracks.push_back({std::stoi(one.substr(0,colon)),std::stoi(one.substr(colon+1))});}}else if(k=="abitrate")t.audioKbps=std::stoi(v);else if(k=="cbr")t.cbr=v!="0";else if(k=="ir")t.refresh=v!="0";else if(k=="key")t.keySeconds=std::clamp(std::stoi(v),-1,600);else if(k=="vbv")t.bufferMs=std::clamp(std::stoi(v),20,2000);else if(k=="preset"&&v.size()==2&&v[0]=='p'&&v[1]>='1'&&v[1]<='7')t.preset=v;}
    if(t.ch<1||t.ch>8||t.kbps<300||t.kbps>100000||t.tracks.size()>8||t.audioKbps<64||t.audioKbps>384)throw std::runtime_error("invalid --stream "+s);
    return t;
}
// Tiles are switched while the process runs (0.2.14): lines "add <--stream text>" and "remove <ch>" on stdin, carried out
// by the main loop. An encoder is closed on its own thread, so the other tiles do not wait for it; a tile that starts
// again waits until its old encoder is gone, two of them must not write under the same number.
static std::mutex commandMu;static std::deque<std::string> commands;
static void readCommands(){
    std::string line;
    while(std::getline(std::cin,line)){
        if(!line.empty()&&line.back()=='\r')line.pop_back();
        if(line=="quit")break;
        if(line.rfind("key ",0)==0){int ch=std::atoi(line.c_str()+4);if(ch>=0&&ch<65)keyRequest[ch]=true;}
        else if(line.rfind("tally ",0)==0)tallyWanted=std::clamp(std::atoi(line.c_str()+6),0,2);
        else if(line.rfind("add ",0)==0||line.rfind("remove ",0)==0){std::lock_guard l(commandMu);commands.push_back(line);}
    }
    running=false;
}
// Pictures lost while a tile starts are not interesting: after 5 s without a new one the count starts at zero.
// Without such a pause the count stays as it is (a real problem).
// Afterwards it goes back to 0 after 60 s without a new one, like "Net drops" (1.0.15); start = drops of the start.
struct DropCount{uint64_t seen=0,base=0,start=0;int quiet=0;bool settled=false;};
struct Tile{std::unique_ptr<TileWorker> worker;DropCount drops;};
struct Closing{int ch;std::shared_ptr<std::atomic<bool>> done;std::thread thread;};
class TileSet {
    std::vector<Closing> closing;
    struct Waiting{TileConfig cfg;std::chrono::steady_clock::time_point since;};std::vector<Waiting> waiting;
public:
    std::vector<Tile> tiles;
    void add(const TileConfig& t){waiting.push_back({t,std::chrono::steady_clock::now()});}
    void remove(int ch){
        std::erase_if(waiting,[ch](const Waiting& w){return w.cfg.ch==ch;});
        for(auto it=tiles.begin();it!=tiles.end();++it)if(it->worker->config().ch==ch){
            auto done=std::make_shared<std::atomic<bool>>(false);
            closing.push_back({ch,done,std::thread([w=std::move(it->worker),done,ch]()mutable{w.reset();*done=true;LOG("TILE_CLOSED ch="<<ch);})});
            tiles.erase(it);return;}
    }
    void step(){
        {std::lock_guard l(commandMu);
         while(!commands.empty()){const std::string line=std::move(commands.front());commands.pop_front();
            try{if(line[0]=='a')add(parseTile(line.substr(4)));else remove(std::atoi(line.c_str()+7));}
            catch(const std::exception& e){LOG("COMMAND_ERROR "<<e.what());}}}
        for(auto it=closing.begin();it!=closing.end();)if(*it->done){it->thread.join();it=closing.erase(it);}else ++it;
        for(auto it=waiting.begin();it!=waiting.end();){
            const int ch=it->cfg.ch;
            if(std::none_of(closing.begin(),closing.end(),[ch](const Closing& c){return c.ch==ch;})){
                keyRequest[ch]=false;tiles.push_back({std::make_unique<TileWorker>(it->cfg),{}});it=waiting.erase(it);continue;}
            // An encoder stuck in the driver never closes: a new process is the only way to get this tile running again.
            if(std::chrono::steady_clock::now()-it->since>std::chrono::seconds(5)){
                LOG("ERROR the old encoder of tile "<<ch<<" does not close: the media process starts anew");TerminateProcess(GetCurrentProcess(),3);}
            ++it;}
    }
    ~TileSet(){tiles.clear();for(auto& c:closing)c.thread.join();}
};
static int send(const std::string& source,const std::vector<TileConfig>& tiles,const ChartSetup& chart){
    MmThread mm;
    std::unique_ptr<MediaInput> input;std::string sourceName;
    if(source=="chart"){input=std::make_unique<ChartInput>(chart);sourceName=input->name();}
    else if(source.rfind("sdi:",0)==0){int port=std::stoi(source.substr(4));input=std::make_unique<SdiInput>(port);
        auto all=sdiDevices();sourceName=port>=1&&port<=int(all.size())?sdiName(all[port-1]):source;}
    else if(source.rfind("omt:",0)==0){input=std::make_unique<OmtInput>(source.substr(4));sourceName=input->name();}
    else if(source.rfind("ndi:",0)==0){input=std::make_unique<NdiInput>(source.substr(4));sourceName=input->name();}
    else throw std::runtime_error("unknown source "+source);
    TileSet set;for(auto& t:tiles)set.add(t);set.step();
    PreviewWorker preview;
    std::thread(readCommands).detach();
    auto lastVideo=std::chrono::steady_clock::now()-std::chrono::seconds(10);auto lastStatus=std::chrono::steady_clock::now();
    int w=0,h=0,n=0,d=1;bool inter=false;uint64_t videoFrames=0,lastFrames=0;
    float peak[32]={};int soundChannels=0; // highest level of each input channel since the last status
    int tallyShown=-1;
    while(running){
        if(fault::due("freeze"))Sleep(INFINITE);
        set.step();
        if(const int t=tallyWanted;t!=tallyShown){tallyShown=t;input->tally(t);}
        OMTMediaFrame* f=input->read(100);
        if(f){
            auto p=std::make_shared<InputPacket>();p->frame=*f;
            if(f->Type==OMTFrameType_Video){p->video.assign((const uint8_t*)f->Data,(const uint8_t*)f->Data+size_t(f->Stride)*f->Height);w=f->Width;h=f->Height;n=f->FrameRateN;d=f->FrameRateD;inter=f->Flags&OMTVideoFlags_Interlaced;lastVideo=std::chrono::steady_clock::now();++videoFrames;}
            else if(f->Type==OMTFrameType_Audio){p->audio.assign((const float*)f->Data,(const float*)f->Data+size_t(f->SamplesPerChannel)*f->Channels);
                soundChannels=std::min(f->Channels,32);float block[32]={};
                for(int c=0;c<soundChannels;++c){const float* x=p->audio.data()+size_t(c)*f->SamplesPerChannel;for(int i=0;i<f->SamplesPerChannel;++i)block[c]=std::max(block[c],std::fabs(x[i]));peak[c]=std::max(peak[c],block[c]);}
                fastLevels(block,0,soundChannels,soundChannels);}
            else continue;
            p->frame.Data=nullptr;if(f->Type==OMTFrameType_Video)p->gpuSlot=std::make_shared<gpu::Slot>();Shared shared=p;
            for(auto& t:set.tiles)t.worker->push(shared);
            if(f->Type==OMTFrameType_Video)preview.offer(shared);
        }
        auto now=std::chrono::steady_clock::now();
        if(now-lastStatus>=std::chrono::seconds(1)){
            endIfGpuLost();
            double secs=std::chrono::duration<double>(now-lastStatus).count();lastStatus=now;bool signal=now-lastVideo<std::chrono::milliseconds(500);
            std::ostringstream o;o<<"{\"source\":"<<jsonStr(source)<<",\"name\":"<<jsonStr(sourceName)<<",\"signal\":"<<(signal?"true":"false")
              <<",\"width\":"<<w<<",\"height\":"<<h<<",\"rate_n\":"<<n<<",\"rate_d\":"<<d<<",\"interlaced\":"<<(inter?"true":"false")<<",\"fps\":"<<std::lround(double(videoFrames-lastFrames)/secs*10)/10.0<<",\"levels\":[";
            for(int c=0;c<soundChannels;++c){if(c)o<<',';o<<(peak[c]>0.00001f?std::lround(20*std::log10(peak[c])):-100);peak[c]=0;}
            o<<"],\"tiles\":[";
            lastFrames=videoFrames;
            for(size_t i=0;i<set.tiles.size();++i){auto& wk=*set.tiles[i].worker;if(i)o<<',';uint64_t cnt=wk.encodeCount.exchange(0),us=wk.encodeUs.exchange(0),prep=wk.prepareUs.exchange(0);
                auto& dc=set.tiles[i].drops;uint64_t raw=wk.dropped.load();
                if(!dc.settled){if(cnt&&raw==dc.seen)++dc.quiet;else dc.quiet=0;dc.seen=raw;if(dc.quiet>=5){dc.settled=true;dc.base=dc.start=raw;dc.quiet=0;LOG("TILE_SETTLED ch="<<wk.config().ch<<" start_drops="<<raw);}}
                else if(raw!=dc.seen){dc.seen=raw;dc.quiet=0;}
                else if(raw>dc.base&&++dc.quiet>=60){LOG("TILE_DROPS ch="<<wk.config().ch<<" encoder drops set back to 0 after 1 minute without a new one (were: "<<(raw-dc.base)<<")");dc.base=raw;dc.quiet=0;}
                o<<"{\"ch\":"<<wk.config().ch<<",\"enc\":"<<jsonStr(wk.config().enc)<<",\"out\":"<<jsonStr(wk.outName())<<",\"frames\":"<<wk.frames.load()<<",\"dropped\":"<<(raw-dc.base)<<",\"start_drops\":"<<(dc.settled?dc.start:raw)<<",\"settled\":"<<(dc.settled?"true":"false")
                 <<",\"encode_ms\":"<<(cnt?std::lround(double(us)/cnt/100)/10.0:0)<<",\"prepare_ms\":"<<(cnt?std::lround(double(prep)/cnt/100)/10.0:0)<<",\"path\":"<<(wk.onGpu?"\"gpu\"":"\"cpu\"")<<",\"bytes\":"<<wk.bytes.load()<<",\"error\":"<<jsonStr(wk.lastError())<<'}';}
            o<<"]}";emitJson(3,0,o.str());
        }
    }
    return 0;
}

// ---- receive: MPEG-TS on stdin -> demux -> decode -> output (SDI / OMT) + preview JPEG + status ----
// The controller (Go) is the SRT caller and pipes the TS bytes in.
#include "audio_join.h"
#include "receive_out.h"
static std::atomic<uint64_t> stdinBytes{0};
// stdin is drained by its own thread into a large buffer (2026-12-03, 4K50 test): before, the decoder thread read the
// pipe itself, so any slow stretch (4K picture download, conversion, OMT send) stopped reading. The controller's
// write blocked, the SRT library's read queue (1024 packets, about 1 s) filled and it dropped packets silently
// (SRT counters stayed 0) -> damaged HEVC and AAC until the next key frame. Now the network side is never held up;
// should the buffer ever fill, the loss is counted and logged here instead of vanishing.
struct StdinRing {
    static constexpr size_t Size=64u<<20; // 64 MB: several seconds even at 100 Mbit/s
    std::vector<uint8_t> buf=std::vector<uint8_t>(Size);size_t head=0,count=0;bool eof=false;
    std::mutex m;std::condition_variable cv;
    std::atomic<uint64_t> overflowBytes{0},fill{0},peak{0};
};
// Never freed: the reading thread is detached and may still write into it while the process ends after an error
// (access violation at the end, found 2026-12-22).
static StdinRing& stdinRing=*new StdinRing;
struct OutItem {AVFrame* frame=nullptr;int64_t time=0;rx::Rate rate;bool interlaced=false;bool preview=false;};
struct OutQueue {std::mutex m;std::condition_variable cv;std::deque<OutItem> items;bool stop=false;std::atomic<uint64_t> skipped{0};};
static OutQueue outQ;
static void startStdinReader(){
    std::thread([]{
        MmThread mm;
        std::vector<uint8_t> chunk(256*1024);HANDLE h=GetStdHandle(STD_INPUT_HANDLE);int64_t lastLog=0;
        for(;;){
            DWORD n=0;if(!ReadFile(h,chunk.data(),DWORD(chunk.size()),&n,nullptr)||n==0)break;
            stdinBytes+=n;bool dropped=false;
            {std::lock_guard l(stdinRing.m);
             if(StdinRing::Size-stdinRing.count<n){dropped=true;stdinRing.overflowBytes+=n;}
             else{size_t tail=(stdinRing.head+stdinRing.count)%StdinRing::Size;size_t first=std::min<size_t>(n,StdinRing::Size-tail);
                  std::memcpy(stdinRing.buf.data()+tail,chunk.data(),first);if(first<n)std::memcpy(stdinRing.buf.data(),chunk.data()+first,n-first);
                  stdinRing.count+=n;stdinRing.fill=stdinRing.count;if(stdinRing.count>stdinRing.peak)stdinRing.peak=stdinRing.count;}}
            if(dropped){const int64_t now=GetTickCount64();if(now-lastLog>=1000){lastLog=now;LOG("INPUT_OVERFLOW decoder too slow, "<<stdinRing.overflowBytes.load()<<" bytes dropped so far");}}
            else stdinRing.cv.notify_one();
        }
        {std::lock_guard l(stdinRing.m);stdinRing.eof=true;}stdinRing.cv.notify_all();
    }).detach();
}
static int stdinRead(void*,uint8_t* buf,int size){
    std::unique_lock l(stdinRing.m);
    stdinRing.cv.wait(l,[]{return stdinRing.count>0||stdinRing.eof||!running;});
    if(stdinRing.count==0)return AVERROR_EOF;
    const size_t n=std::min<size_t>(size_t(size),stdinRing.count);const size_t first=std::min(n,StdinRing::Size-stdinRing.head);
    std::memcpy(buf,stdinRing.buf.data()+stdinRing.head,first);if(first<n)std::memcpy(buf+first,stdinRing.buf.data(),n-first);
    stdinRing.head=(stdinRing.head+n)%StdinRing::Size;stdinRing.count-=n;stdinRing.fill=stdinRing.count;
    return int(n);
}
// The controller closed the stream before any data came (receiver stopped or changed while it waited for a caller):
// a normal end. FFmpeg calls an empty stream "invalid data", which filled the logs with false errors.
struct EndedWithoutData:std::runtime_error{EndedWithoutData():std::runtime_error("stopped before any data arrived"){}};
static AVHWDeviceType hwType(const std::string& n){
    if(n=="cuda")return AV_HWDEVICE_TYPE_CUDA;if(n=="d3d11va")return AV_HWDEVICE_TYPE_D3D11VA;if(n=="qsv")return AV_HWDEVICE_TYPE_QSV;return AV_HWDEVICE_TYPE_NONE;
}
static AVPixelFormat hwPix(AVHWDeviceType t){
    switch(t){case AV_HWDEVICE_TYPE_CUDA:return AV_PIX_FMT_CUDA;case AV_HWDEVICE_TYPE_D3D11VA:return AV_PIX_FMT_D3D11;case AV_HWDEVICE_TYPE_QSV:return AV_PIX_FMT_QSV;default:return AV_PIX_FMT_NONE;}
}
static AVPixelFormat pickFormat(AVCodecContext* c,const AVPixelFormat* list){
    auto want=AVPixelFormat(intptr_t(c->opaque));
    for(auto p=list;*p!=AV_PIX_FMT_NONE;++p)if(*p==want)return *p;
    for(auto p=list;*p!=AV_PIX_FMT_NONE;++p)if(!(av_pix_fmt_desc_get(*p)->flags&AV_PIX_FMT_FLAG_HWACCEL))return *p; // profile not supported in hardware: software
    return AV_PIX_FMT_NONE;
}
// cand: "cuda" | "d3d11va" | "qsv" | "software"
static AVCodecContext* openDecoder(const AVCodecParameters* par,const std::string& cand,std::string& err){
    AVHWDeviceType t=hwType(cand);const AVCodec* codec=nullptr;
    if(cand=="qsv")codec=avcodec_find_decoder_by_name(par->codec_id==AV_CODEC_ID_HEVC?"hevc_qsv":"h264_qsv");else codec=avcodec_find_decoder(par->codec_id);
    if(!codec){err="decoder not in this FFmpeg build";return nullptr;}
    AVCodecContext* c=avcodec_alloc_context3(codec);avcodec_parameters_to_context(c,par);c->flags|=AV_CODEC_FLAG_LOW_DELAY;
    if(t!=AV_HWDEVICE_TYPE_NONE){
        c->extra_hw_frames=4; // pictures held by the output queue (3 waiting + 1 being downloaded)
        AVBufferRef* dev=nullptr;int r=av_hwdevice_ctx_create(&dev,t,nullptr,nullptr,0);
        if(r<0){err=averr(r);avcodec_free_context(&c);return nullptr;}
        c->hw_device_ctx=dev;if(cand!="qsv"){c->opaque=(void*)intptr_t(hwPix(t));c->get_format=pickFormat;}
    }else{c->thread_type=FF_THREAD_SLICE;c->thread_count=0;} // slice threads: no frame delay
    int r=avcodec_open2(c,codec,nullptr);if(r<0){err=averr(r);avcodec_free_context(&c);return nullptr;}
    return c;
}
static std::string fpsText(double v){return std::to_string(std::lround(v*10)/10.0);}
// Sound sent to the output (0.2.8): "all", "pairN" (stereo group N = channels 2N-1, 2N) or "monoN" (channel N on both sides).
static std::string soundPick="all";
static std::vector<float>& pickSound(std::vector<float>& planar,std::vector<float>& picked,int count,int& channels){
    int a=-1,b=-1;
    if(soundPick.rfind("pair",0)==0){const int n=std::atoi(soundPick.c_str()+4);if(n>=1&&n<=8){a=2*n-2;b=2*n-1;}}
    else if(soundPick.rfind("mono",0)==0){const int n=std::atoi(soundPick.c_str()+4);if(n>=1&&n<=16)a=b=n-1;}
    if(a<0)return planar;
    picked.assign(size_t(count)*2,0.f);
    if(a<channels)std::memcpy(picked.data(),planar.data()+size_t(a)*count,size_t(count)*4);
    if(b<channels)std::memcpy(picked.data()+count,planar.data()+size_t(b)*count,size_t(count)*4);
    channels=2;return picked;
}
static int receive(const std::vector<std::string>& cands,const std::string& outSpec,const std::string& omtName){
    MmThread mm;
    LOG("MMCSS "<<(mm.h?"Playback":"not available"));
    std::mutex tm;std::string codecName,decoderName,audioName;
    ComScope com;std::unique_ptr<rx::Output> output;
    if(outSpec.rfind("sdi:",0)==0)output=std::make_unique<rx::SdiPlayout>(std::stoi(outSpec.substr(4)));
    else if(outSpec=="omt")output=std::make_unique<rx::OmtPlayout>(omtName);
    else if(outSpec=="ndi")output=std::make_unique<rx::NdiPlayout>(omtName);
    std::mutex om; // output->status() is read by the status thread
    std::atomic<int> interlaceBy{0}; // 1 = standard signalling, 2 = FastVideo marker only, 3 = both
    std::atomic<uint64_t> soundBlocks{0};std::atomic<int64_t> convertUs{0},convertCount{0};
    // decoder thread, per picture: decoding (send + receive), download from the GPU, preview (every few pictures)
    std::atomic<int64_t> decodeUs{0},downloadUs{0},previewUs{0},timedFrames{0},downloadCount{0},previewCount{0},behindSkips{0};
    std::atomic<int64_t> sendUs{0},sendCount{0},soundWaitMaxUs{0}; // output->picture() per picture; decoder waiting for om (sound)
    std::atomic<int> w{0},h{0},rn{0},rd{1};std::atomic<bool> inter{false};
    std::atomic<uint64_t> frames{0},errors{0};std::atomic<int64_t> lastFrameMs{-100000};
    std::atomic<int> downloadFails{0}; // in a row
    // Sound level for the tile: highest level of each received channel since the last status (all tracks in a row,
    // vMix 4x stereo = channels 1..8). Guarded by tm.
    float peak[64]={};std::vector<int> trackChannels;int64_t lastSoundMs=-100000;
    auto nowMs=[]{return int64_t(std::chrono::duration_cast<std::chrono::milliseconds>(std::chrono::steady_clock::now().time_since_epoch()).count());};
    std::thread status([&]{
        uint64_t last=0;auto t0=std::chrono::steady_clock::now();
        while(running){
            for(int i=0;i<10&&running;++i)std::this_thread::sleep_for(std::chrono::milliseconds(100));
            auto now=std::chrono::steady_clock::now();double secs=std::chrono::duration<double>(now-t0).count();t0=now;
            uint64_t f=frames.load();double fps=secs>0?double(f-last)/secs:0;last=f;
            std::string outJson="null";if(output){std::lock_guard l(om);outJson=output->status();}
            const int64_t cn=convertCount.exchange(0),cu=convertUs.exchange(0);
            const int64_t tn=timedFrames.exchange(0),tdec=decodeUs.exchange(0),tdl=downloadUs.exchange(0),tpv=previewUs.exchange(0);
            const int64_t dn=downloadCount.exchange(0),pn=previewCount.exchange(0),sn=sendCount.exchange(0),su=sendUs.exchange(0),swm=soundWaitMaxUs.exchange(0);
            auto per=[](int64_t us,int64_t n){return n?std::lround(double(us)/n/100)/10.0:0.0;};
            std::ostringstream o;{std::lock_guard l(tm);
            // channels known from decoded sound; none for 1.5 s (sound gone) = no bars
            std::string levels;int total=0;for(int c:trackChannels)total+=c;
            if(nowMs()-lastSoundMs>1500)total=0;
            for(int c=0;c<total&&c<64;++c){if(c)levels+=',';levels+=std::to_string(peak[c]>0.00001f?std::lround(20*std::log10(peak[c])):-100);}
            std::fill(std::begin(peak),std::end(peak),0.0f);
            o<<"{\"levels\":["<<levels<<"],\"signal\":"<<(nowMs()-lastFrameMs<700?"true":"false")<<",\"width\":"<<w<<",\"height\":"<<h<<",\"rate_n\":"<<rn<<",\"rate_d\":"<<rd<<",\"interlaced\":"<<(inter?"true":"false")
             <<",\"fps\":"<<fpsText(fps)<<",\"codec\":"<<jsonStr(codecName)<<",\"decoder\":"<<jsonStr(decoderName)<<",\"audio\":"<<jsonStr(audioName)<<",\"frames\":"<<f<<",\"errors\":"<<errors.load()<<",\"interlace_by\":"<<interlaceBy.load()<<",\"sound_blocks\":"<<soundBlocks.load()<<",\"in_overflow\":"<<stdinRing.overflowBytes.load()<<",\"in_buffer_peak\":"<<stdinRing.peak.exchange(stdinRing.fill.load())<<",\"out_skipped\":"<<outQ.skipped.load()<<",\"convert_ms\":"<<(cn?std::lround(double(cu)/cn/100)/10.0:0)<<",\"decode_ms\":"<<per(tdec,tn)<<",\"download_ms\":"<<per(tdl,dn)<<",\"preview_ms\":"<<per(tpv,pn)<<",\"behind_skips\":"<<behindSkips.load()<<",\"send_ms\":"<<per(su,sn)<<",\"sound_wait_max_ms\":"<<std::lround(double(swm)/100)/10.0<<",\"output\":"<<outJson<<"}";}
            emitJson(3,0,o.str());
        }
    });
    // preview encoder (384x216 JPEG, 12.5 per second)
    const int PW=384,PH=216;AVCodecContext* jc=nullptr;AVFrame* jf=nullptr;SwsContext* jsws=nullptr;AVPacket* jp=av_packet_alloc();
    {const AVCodec* mj=avcodec_find_encoder(AV_CODEC_ID_MJPEG);jc=avcodec_alloc_context3(mj);jc->width=PW;jc->height=PH;jc->pix_fmt=AV_PIX_FMT_YUVJ420P;jc->time_base={1,5};jc->flags|=AV_CODEC_FLAG_QSCALE;jc->global_quality=FF_QP2LAMBDA*6;
     if(avcodec_open2(jc,mj,nullptr)<0)avcodec_free_context(&jc);else{jf=av_frame_alloc();jf->format=jc->pix_fmt;jf->width=PW;jf->height=PH;av_frame_get_buffer(jf,0);}}
    int64_t lastPreview=0;int result=0;
    auto makePreview=[&](AVFrame* use){
        const auto p0=std::chrono::steady_clock::now();
        jsws=sws_getCachedContext(jsws,use->width,use->height,AVPixelFormat(use->format),PW,PH,AV_PIX_FMT_YUVJ420P,SWS_FAST_BILINEAR,nullptr,nullptr,nullptr);
        if(jsws){auto cs=sws_getCoefficients(use->height>=720?SWS_CS_ITU709:SWS_CS_ITU601);sws_setColorspaceDetails(jsws,cs,use->color_range==AVCOL_RANGE_JPEG?1:0,cs,1,0,1<<16,1<<16);
            av_frame_make_writable(jf);sws_scale(jsws,use->data,use->linesize,0,use->height,jf->data,jf->linesize);jf->pts++;
            if(avcodec_send_frame(jc,jf)>=0)while(avcodec_receive_packet(jc,jp)==0){emitFastLevels();emit(2,0,jp->data,size_t(jp->size));av_packet_unref(jp);}}
        previewUs+=int64_t(std::chrono::duration_cast<std::chrono::microseconds>(std::chrono::steady_clock::now()-p0).count());++previewCount;
    };
    try{
        startStdinReader();
        constexpr int bufSize=1316*16;
        AVFormatContext* fmt=avformat_alloc_context();fmt->pb=avio_alloc_context((uint8_t*)av_malloc(bufSize),bufSize,0,nullptr,&stdinRead,nullptr,nullptr);fmt->flags|=AVFMT_FLAG_CUSTOM_IO;
        AVDictionary* o=nullptr;av_dict_set(&o,"probesize","2000000",0);av_dict_set(&o,"analyzeduration","1500000",0);
        int r=avformat_open_input(&fmt,"",nullptr,&o);av_dict_free(&o);
        if(r<0){if(!running||r==AVERROR_EOF||stdinBytes==0)throw EndedWithoutData();throw std::runtime_error("not an MPEG-TS stream: "+averr(r));}
        if(avformat_find_stream_info(fmt,nullptr)<0)throw std::runtime_error("no streams found in the data");
        int vi=av_find_best_stream(fmt,AVMEDIA_TYPE_VIDEO,-1,-1,nullptr,0),ai=av_find_best_stream(fmt,AVMEDIA_TYPE_AUDIO,-1,-1,nullptr,0);
        if(vi<0)throw std::runtime_error("the stream has no video");
        AVStream* vs=fmt->streams[vi];
        if(vs->codecpar->codec_id!=AV_CODEC_ID_H264&&vs->codecpar->codec_id!=AV_CODEC_ID_HEVC)throw std::runtime_error(std::string("unsupported video codec ")+avcodec_get_name(vs->codecpar->codec_id));
        AVRational fr=vs->avg_frame_rate.num?vs->avg_frame_rate:vs->r_frame_rate;if(fr.num>0&&fr.den>0){rn=fr.num;rd=fr.den;}
        {std::lock_guard l(tm);codecName=avcodec_get_name(vs->codecpar->codec_id);
         if(ai>=0){auto ap=fmt->streams[ai]->codecpar;int tracks=0,total=0;for(unsigned i=0;i<fmt->nb_streams;++i){auto q=fmt->streams[i]->codecpar;if(q->codec_type==AVMEDIA_TYPE_AUDIO&&q->codec_id==ap->codec_id){++tracks;total+=q->ch_layout.nb_channels;}}
             audioName=std::string(avcodec_get_name(ap->codec_id))+" "+std::to_string(total)+"ch "+std::to_string(ap->sample_rate)+(tracks>1?" ("+std::to_string(tracks)+" tracks)":"");}}
        // Sound is always decoded (level bars of the tile; AAC costs little), handed on only when there is an output:
        // one decoder per AAC track, several tracks joined (vMix: 4x stereo).
        std::vector<int> audioStreams;std::vector<AVCodecContext*> audioDec;AudioJoin join;
        {
            for(unsigned i=0;i<fmt->nb_streams;++i){auto ap=fmt->streams[i]->codecpar;
                if(ap->codec_type!=AVMEDIA_TYPE_AUDIO||ap->codec_id!=AV_CODEC_ID_AAC)continue;
                const AVCodec* a=avcodec_find_decoder(ap->codec_id);if(!a)continue;AVCodecContext* c=avcodec_alloc_context3(a);avcodec_parameters_to_context(c,ap);c->pkt_timebase=fmt->streams[i]->time_base;
                if(avcodec_open2(c,a,nullptr)<0){avcodec_free_context(&c);LOG("AUDIO_DECODER_FAIL stream "<<i);continue;}
                audioStreams.push_back(int(i));audioDec.push_back(c);}
            join.setTracks(int(audioStreams.size()));
            std::lock_guard l(tm);trackChannels.assign(audioStreams.size(),0);
        }
        std::vector<float> picked;
        auto handSound=[&](std::vector<float>& planar,int count,int channels,int64_t time,int rate){
            std::vector<float>& use=pickSound(planar,picked,count,channels);
            const auto w0=std::chrono::steady_clock::now();std::lock_guard l(om);
            const int64_t waited=int64_t(std::chrono::duration_cast<std::chrono::microseconds>(std::chrono::steady_clock::now()-w0).count());
            for(int64_t m=soundWaitMaxUs.load();waited>m&&!soundWaitMaxUs.compare_exchange_weak(m,waited););
            output->sound(use,count,channels,time,rate);++soundBlocks;};
        AVFrame* audioFrame=av_frame_alloc();std::vector<float> planar;
        auto audioPacket=[&](size_t track,AVPacket* packet){
            AVCodecContext* c=audioDec[track];if(avcodec_send_packet(c,packet)<0)return;
            while(avcodec_receive_frame(c,audioFrame)>=0){
                const int n=audioFrame->nb_samples,channels=audioFrame->ch_layout.nb_channels;
                if(audioFrame->format==AV_SAMPLE_FMT_FLTP&&n>0&&channels>0&&channels<=32&&audioFrame->best_effort_timestamp!=AV_NOPTS_VALUE){
                    const int64_t time=av_rescale_q(audioFrame->best_effort_timestamp,c->pkt_timebase,AVRational{1,10000000});
                    {float block[32]={};
                     for(int ch=0;ch<channels;++ch){const float* x=reinterpret_cast<const float*>(audioFrame->extended_data[ch]);for(int i=0;i<n;++i)block[ch]=std::max(block[ch],std::fabs(x[i]));}
                     std::lock_guard l(tm);
                     if(track<trackChannels.size()){trackChannels[track]=channels;int first=0,total=0;for(size_t k=0;k<trackChannels.size();++k){if(k<track)first+=trackChannels[k];total+=trackChannels[k];}
                         for(int ch=0;ch<channels&&first+ch<64;++ch)peak[first+ch]=std::max(peak[first+ch],block[ch]);
                         fastLevels(block,first,channels,total);}
                     lastSoundMs=nowMs();}
                    if(!output){av_frame_unref(audioFrame);continue;}
                    planar.resize(size_t(n)*channels);for(int ch=0;ch<channels;++ch)std::memcpy(planar.data()+size_t(ch)*n,audioFrame->extended_data[ch],size_t(n)*4);
                    if(audioDec.size()==1)handSound(planar,n,channels,time,audioFrame->sample_rate);
                    else join.push(int(track),planar,n,channels,time,audioFrame->sample_rate,handSound);
                }
                av_frame_unref(audioFrame);
            }
        };
        std::vector<uint8_t> uyvy;SwsContext* outSws=nullptr;rx::Rate outRate;if(fr.num>0&&fr.den>0)outRate={fr.num,fr.den};int64_t previousTime=-1;
        // Output in two threads (0.2.6); while one picture is being sent, the next one is already being fetched:
        //  fetch: download from the GPU into a reused buffer (NV12 in one piece, as OMT takes it), preview;
        //  send:  OMT gets NV12 as it is (progressive pictures), SDI and interlaced pictures are turned into UYVY first.
        // 0.2.5 did download + conversion + send one after the other in one thread (on .104 about 9 ms of a 20 ms frame),
        // and the download allocated a fresh 12 MB buffer for every 4K picture.
        // At most 3 pictures wait for the fetch and 2 for the send; when behind, the oldest waiting one is skipped (counted).
        struct SendQueue{std::mutex m;std::condition_variable cv;std::deque<OutItem> items;bool stop=false;} sendQ;
        struct OutThreads{SendQueue& sq;std::thread fetch,send;
            void finish(){{std::lock_guard l(outQ.m);outQ.stop=true;}outQ.cv.notify_all();{std::lock_guard l(sq.m);sq.stop=true;}sq.cv.notify_all();
                if(fetch.joinable())fetch.join();if(send.joinable())send.join();
                {std::lock_guard l(outQ.m);for(auto& it:outQ.items)av_frame_free(&it.frame);outQ.items.clear();}
                {std::lock_guard l(sq.m);for(auto& it:sq.items)av_frame_free(&it.frame);sq.items.clear();}}
            ~OutThreads(){finish();}} outThread{sendQ};
        const bool nv12Out=output&&output->takesNv12();
        auto usUntilNow=[](std::chrono::steady_clock::time_point a){return int64_t(std::chrono::duration_cast<std::chrono::microseconds>(std::chrono::steady_clock::now()-a).count());};
        if(output){outQ.stop=false;
            outThread.fetch=std::thread([&]{
                MmThread mm;AVBufferPool* pool=nullptr;size_t poolSize=0;
                for(;;){OutItem it;
                    {std::unique_lock l(outQ.m);outQ.cv.wait(l,[]{return outQ.stop||!outQ.items.empty();});if(outQ.stop)break;it=outQ.items.front();outQ.items.pop_front();}
                    if(it.frame->hw_frames_ctx){const auto x0=std::chrono::steady_clock::now();
                        AVFrame* cpu=av_frame_alloc();bool ok=false;
                        const auto* hc=reinterpret_cast<const AVHWFramesContext*>(it.frame->hw_frames_ctx->data);
                        if(cpu&&hc->sw_format==AV_PIX_FMT_NV12&&!(it.frame->width&1)&&!(it.frame->height&1)&&hc->width>=it.frame->width&&hc->height>=it.frame->height){
                            // The target has the size of the decoder's picture pool (QSV: 3840x2176 for 2160 lines, its copy step
                            // refuses anything else: "Error synchronizing the operation"); afterwards the UV plane is moved up so
                            // that it follows the visible lines directly, as OMT expects NV12.
                            const int w=it.frame->width,h=it.frame->height,pw=hc->width,ph=hc->height;const size_t need=size_t(pw)*ph*3/2;
                            if(need!=poolSize){av_buffer_pool_uninit(&pool);pool=av_buffer_pool_init(need,nullptr);poolSize=need;}
                            if(pool&&(cpu->buf[0]=av_buffer_pool_get(pool))){
                                cpu->format=AV_PIX_FMT_NV12;cpu->width=pw;cpu->height=ph;
                                cpu->data[0]=cpu->buf[0]->data;cpu->data[1]=cpu->buf[0]->data+size_t(pw)*ph;cpu->linesize[0]=cpu->linesize[1]=pw;
                                ok=av_hwframe_transfer_data(cpu,it.frame,0)>=0;
                                if(ok&&ph!=h){std::memmove(cpu->data[0]+size_t(pw)*h,cpu->data[1],size_t(pw)*h/2);cpu->data[1]=cpu->data[0]+size_t(pw)*h;}
                                cpu->width=w;cpu->height=h;}}
                        else if(cpu)ok=av_hwframe_transfer_data(cpu,it.frame,0)>=0; // 10 bit and the like: FFmpeg allocates
                        if(fault::due("download"))ok=false;
                        if(!ok){++errors;++downloadFails;av_frame_free(&cpu);av_frame_free(&it.frame);continue;}
                        downloadFails=0;
                        cpu->color_range=it.frame->color_range;av_frame_free(&it.frame);it.frame=cpu;
                        downloadUs+=usUntilNow(x0);++downloadCount;}
                    if(it.preview)makePreview(it.frame);
                    {std::lock_guard l(sendQ.m);if(sendQ.items.size()>=2){av_frame_free(&sendQ.items.front().frame);sendQ.items.pop_front();++outQ.skipped;}sendQ.items.push_back(it);}
                    sendQ.cv.notify_one();
                }
                av_buffer_pool_uninit(&pool); // buffers still in use free themselves later
            });
            outThread.send=std::thread([&]{
                MmThread mm;
                for(;;){OutItem it;
                    {std::unique_lock l(sendQ.m);sendQ.cv.wait(l,[&]{return sendQ.stop||!sendQ.items.empty();});if(sendQ.stop)break;it=sendQ.items.front();sendQ.items.pop_front();}
                    AVFrame* use=it.frame;const int ow=use->width&~1,oh=use->height&~1;const bool il=it.interlaced;
                    // NV12 in one piece to OMT; interlaced pictures need the field-wise colour handling of toUyvy
                    if(nv12Out&&!il&&use->format==AV_PIX_FMT_NV12&&use->width==ow&&use->height==oh&&use->linesize[0]==ow&&use->linesize[1]==ow&&use->data[1]==use->data[0]+size_t(ow)*oh){
                        {std::lock_guard l(om);const auto s0=std::chrono::steady_clock::now();output->pictureNv12(use->data[0],ow,oh,it.rate,it.time);sendUs+=usUntilNow(s0);++sendCount;}
                        av_frame_free(&it.frame);continue;}
                    const auto c0=std::chrono::steady_clock::now();
                    if(use->format==AV_PIX_FMT_NV12)rx::toUyvy(use->data[0],use->linesize[0],use->data[1],use->linesize[1],nullptr,0,true,il,ow,oh,uyvy);
                    else if(use->format==AV_PIX_FMT_YUV420P||use->format==AV_PIX_FMT_YUVJ420P)rx::toUyvy(use->data[0],use->linesize[0],use->data[1],use->linesize[1],use->data[2],use->linesize[2],false,il,ow,oh,uyvy);
                    else{ // for example 10 bit
                        outSws=sws_getCachedContext(outSws,ow,oh,AVPixelFormat(use->format),ow,oh,AV_PIX_FMT_UYVY422,SWS_POINT,nullptr,nullptr,nullptr);
                        if(outSws){uyvy.resize(size_t(ow)*2*oh);uint8_t* dst[4]={uyvy.data()};int ds[4]={ow*2};sws_scale(outSws,use->data,use->linesize,0,oh,dst,ds);}}
                    av_frame_free(&it.frame);
                    convertUs+=usUntilNow(c0);++convertCount;
                    if(uyvy.size()==size_t(ow)*2*oh){std::lock_guard l(om);const auto s0=std::chrono::steady_clock::now();output->picture(uyvy,ow,oh,it.rate,il,it.time);sendUs+=usUntilNow(s0);++sendCount;}
                }
            });}
        size_t ci=0;AVCodecContext* dec=nullptr;std::string derr;
        auto openNext=[&]()->bool{
            if(dec)avcodec_free_context(&dec);
            while(ci<cands.size()){const std::string c=cands[ci++];dec=openDecoder(vs->codecpar,c,derr);
                if(dec){{std::lock_guard l(tm);decoderName=c;}LOG("DECODER "<<c);return true;}
                LOG("DECODER_FAIL "<<c<<" "<<derr);}
            return false;};
        if(!openNext())throw std::runtime_error("no decoder opens: "+derr);
        AVPacket* pkt=av_packet_alloc();AVFrame *fr1=av_frame_alloc(),*sw=av_frame_alloc();
        bool gotFrame=false;int badPackets=0,silentPackets=0;bool markedInterlaced=false;int joinRefused=0;
        // The sender may change what it sends while the connection stays (other sound choice, other codec). The
        // stream was analysed once, so a change means: end, and the controller starts a fresh process.
        auto layout=[&]{std::string x;for(unsigned i=0;i<fmt->nb_streams;++i){auto q=fmt->streams[i]->codecpar;
            if(q->codec_type==AVMEDIA_TYPE_VIDEO||q->codec_type==AVMEDIA_TYPE_AUDIO)x+=std::to_string(i)+":"+std::to_string(int(q->codec_id))+";";}return x;};
        const std::string startLayout=layout();const AVCodecID startCodec=vs->codecpar->codec_id;
        std::vector<int64_t> trackSeen(fmt->nb_streams,nowMs());int64_t layoutChecked=nowMs(),videoSeen=nowMs();
        bool audioKnown;{std::lock_guard l(tm);audioKnown=!audioName.empty();}std::vector<int> adtsChannels(fmt->nb_streams,0);int adtsRate=0;
        // 0.2.5 catching up: the input waits in a 64 MB buffer, so a decoder that is slower than the stream for a while
        // (GPU busy with vMix, ...) used to fall behind for good and the delay grew. When more than 0.3 s of stream
        // waits (twice in a row, 200 ms apart), the waiting data is thrown away, the sender is asked for a key picture
        // (kind 5 -> Go -> FVKEYREQ1) and video packets are skipped until one the decoder can start with (at most 3 s).
        double byteRate=0;int64_t rateT0=0,behindCheck=0,firstFrameAt=0,lastSkip=-100000,waitKeySince=0;uint64_t rateB0=0;bool waitKey=false;int overCount=0;
        auto checkBehind=[&](int64_t now){
            if(!gotFrame||now-behindCheck<200)return;behindCheck=now;if(!firstFrameAt)firstFrameAt=now;
            const uint64_t b=stdinBytes.load();
            if(!rateT0){rateT0=now;rateB0=b;}
            else if(now-rateT0>=1000){const double rate=double(b-rateB0)*1000.0/double(now-rateT0);byteRate=byteRate>0?byteRate*0.7+rate*0.3:rate;rateT0=now;rateB0=b;}
            const size_t fill=stdinRing.fill.load();
            if(byteRate<=0||now-firstFrameAt<3000||now-lastSkip<2000||double(fill)<=std::max(byteRate*0.3,1e6)){overCount=0;return;}
            if(++overCount<2)return;overCount=0;
            size_t dropped;
            {std::lock_guard l(stdinRing.m);dropped=stdinRing.count/188*188; // whole TS packets: the stream stays aligned
             stdinRing.head=(stdinRing.head+dropped)%StdinRing::Size;stdinRing.count-=dropped;stdinRing.fill=stdinRing.count;}
            avcodec_flush_buffers(dec);
            {std::lock_guard l(outQ.m);for(auto& it:outQ.items)av_frame_free(&it.frame);outQ.items.clear();}
            ++behindSkips;lastSkip=now;waitKey=true;waitKeySince=now;
            emit(5,0,nullptr,0);
            LOG("BEHIND "<<std::lround(double(dropped)*1000.0/byteRate)<<" ms of stream skipped ("<<dropped<<" bytes), key picture requested");
        };
        // A decoder that worked and then delivers nothing more (graphics driver reset) only counted errors and stayed black
        // for good (0.2.13). Packets it was given since its last picture; a pause in the stream does not count.
        int fedWithoutPicture=0;
        while(running){
            if(gotFrame&&fault::due("stuck"))Sleep(INFINITE);
            r=av_read_frame(fmt,pkt);if(r<0)break;
            checkBehind(nowMs());
            {const int64_t now=nowMs();
             if(size_t(pkt->stream_index)<trackSeen.size())trackSeen[size_t(pkt->stream_index)]=now;
             if(pkt->stream_index==vi){
                 // after an interruption of the whole stream the sound tracks get a new chance
                 if(now-videoSeen>1500)for(auto& t:trackSeen)t=now;videoSeen=now;}
             if(now-layoutChecked>=500){layoutChecked=now;
                 if(layout()!=startLayout||vs->codecpar->codec_id!=startCodec){av_packet_unref(pkt);throw std::runtime_error("the stream changed (tracks or codec): reading it anew");}
                 // a sound track that stopped while the picture goes on: the sender sends fewer tracks now
                 if(now-videoSeen<500)for(unsigned i=0;i<fmt->nb_streams&&i<trackSeen.size();++i)if(fmt->streams[i]->codecpar->codec_type==AVMEDIA_TYPE_AUDIO&&now-trackSeen[i]>4000){av_packet_unref(pkt);throw std::runtime_error("a sound track ended: reading the stream anew");}
             }}
            if(pkt->stream_index!=vi){
                // Started during a pause in the sound (e.g. the sender's sound was gone): the analysis found no sound
                // details and the tile showed no sound for good, although it is decoded once it comes. The ADTS head
                // of the first packets tells rate and channels.
                if(!audioKnown&&size_t(pkt->stream_index)<adtsChannels.size()&&pkt->size>=7&&pkt->data[0]==0xFF&&(pkt->data[1]&0xF6)==0xF0){
                    static const int rates[13]={96000,88200,64000,48000,44100,32000,24000,22050,16000,12000,11025,8000,7350};
                    const int sfi=(pkt->data[2]>>2)&15,ch=((pkt->data[2]&1)<<2)|(pkt->data[3]>>6);
                    if(sfi<13&&ch>0){adtsChannels[size_t(pkt->stream_index)]=ch;adtsRate=rates[sfi];
                        int tracks=0,seen=0,total=0;for(unsigned i=0;i<fmt->nb_streams&&i<adtsChannels.size();++i)if(fmt->streams[i]->codecpar->codec_type==AVMEDIA_TYPE_AUDIO&&fmt->streams[i]->codecpar->codec_id==AV_CODEC_ID_AAC){++tracks;if(adtsChannels[i]){++seen;total+=adtsChannels[i];}}
                        if(tracks>0&&seen==tracks){audioKnown=true;std::lock_guard l(tm);audioName="aac "+std::to_string(total)+"ch "+std::to_string(adtsRate)+(tracks>1?" ("+std::to_string(tracks)+" tracks)":"");}}}
                for(size_t t=0;t<audioStreams.size();++t)if(pkt->stream_index==audioStreams[t])audioPacket(t,pkt);
                av_packet_unref(pkt);continue;}
            if(waitKey){
                if(startsClean(pkt,startCodec)||nowMs()-waitKeySince>3000)waitKey=false;
                else{av_packet_unref(pkt);continue;}}
            auto d0=std::chrono::steady_clock::now();auto since=[](auto a){return int64_t(std::chrono::duration_cast<std::chrono::microseconds>(std::chrono::steady_clock::now()-a).count());};
            int s=gotFrame&&fault::due("decoder")?AVERROR_EXTERNAL:avcodec_send_packet(dec,pkt);av_packet_unref(pkt);decodeUs+=since(d0);
            if(gotFrame&&++fedWithoutPicture>=100&&nowMs()-lastFrameMs>5000)throw std::runtime_error("the decoder delivers no pictures any more: starting anew");
            if(downloadFails>=100)throw std::runtime_error("the pictures do not come back from the graphics card any more: starting anew");
            // Joined in the middle of a picture group: until the next key frame the decoder has no SPS/PPS and refuses
            // packets as invalid data. Those counted as decoder failures and moved a working hardware decoder to the next
            // candidate (2026-12-01: cuda -> d3d11va -> qsv -> restart). Before the first picture they count 1/15 now.
            if(s<0&&s!=AVERROR(EAGAIN)){++errors;if(gotFrame||s!=AVERROR_INVALIDDATA||++joinRefused%15==0)++badPackets;}
            // A hardware decoder that never delivers a picture: move on to the next candidate.
            if(!gotFrame&&(badPackets>=5||++silentPackets>=200)){badPackets=silentPackets=joinRefused=0;if(!openNext())throw std::runtime_error("no decoder produces pictures: "+derr);continue;}
            for(;;){d0=std::chrono::steady_clock::now();if(avcodec_receive_frame(dec,fr1)<0){decodeUs+=since(d0);break;}decodeUs+=since(d0);++timedFrames;
                gotFrame=true;fedWithoutPicture=0;++frames;lastFrameMs=nowMs();w=fr1->width;h=fr1->height;
                // Interlaced: as the stream says (H.264 picture timing), or by the marker of a FastVideo sender.
                const bool flagged=(fr1->flags&AV_FRAME_FLAG_INTERLACED)!=0;markedInterlaced=false;
                for(int k=0;k<fr1->nb_side_data;++k){const AVFrameSideData* sd=fr1->side_data[k];if(sd->type==AV_FRAME_DATA_SEI_UNREGISTERED&&sd->size>=18&&!std::memcmp(sd->data,ilace::uuid,16))markedInterlaced=true;}
                const bool isInterlaced=flagged||markedInterlaced;inter=isInterlaced;interlaceBy=flagged?(markedInterlaced?3:1):(markedInterlaced?2:0);
                bool hw=fr1->hw_frames_ctx!=nullptr;
                {std::lock_guard l(tm);if(!hw&&decoderName!="software"&&hwType(decoderName)!=AV_HWDEVICE_TYPE_NONE)decoderName="software";}
                int64_t t=nowMs();
                const int gap=previewGapMs();const bool previewDue=jc&&gap>0&&t-lastPreview>=gap;
                bool queued=false;
                if(output&&fr1->best_effort_timestamp!=AV_NOPTS_VALUE){
                    const int64_t time=av_rescale_q(fr1->best_effort_timestamp,vs->time_base,AVRational{1,10000000});
                    rx::Rate found;if(previousTime>=0&&rx::nearestRate(time-previousTime,found))outRate=found;previousTime=time;
                    // the picture stays on the GPU; download, conversion and sending happen in the output thread
                    if(AVFrame* copy=av_frame_clone(fr1)){std::lock_guard l(outQ.m);
                        if(outQ.items.size()>=3){av_frame_free(&outQ.items.front().frame);outQ.items.pop_front();++outQ.skipped;}
                        outQ.items.push_back({copy,time,outRate,isInterlaced,previewDue});queued=true;}
                    outQ.cv.notify_one();
                    if(previewDue)lastPreview=t;
                }
                if(previewDue&&!queued){lastPreview=t;AVFrame* use=fr1; // no output: only the preview needs the picture
                    if(hw){av_frame_unref(sw);const auto x0=std::chrono::steady_clock::now();if(av_hwframe_transfer_data(sw,fr1,0)<0){++errors;++downloadFails;av_frame_unref(fr1);continue;}downloadFails=0;
                        downloadUs+=since(x0);++downloadCount;sw->color_range=fr1->color_range;use=sw;}
                    makePreview(use);}
                av_frame_unref(fr1);
            }
        }
        outThread.finish(); // before outSws goes
        av_packet_free(&pkt);av_frame_free(&fr1);av_frame_free(&sw);if(dec)avcodec_free_context(&dec);
        av_frame_free(&audioFrame);for(auto& c:audioDec)avcodec_free_context(&c);if(outSws)sws_freeContext(outSws);
    }catch(const EndedWithoutData& e){LOG("ENDED "<<e.what());}
    catch(const std::exception& e){LOG("ERROR "<<e.what());result=1;}
    running=false;status.join();
    if(jsws)sws_freeContext(jsws);av_frame_free(&jf);avcodec_free_context(&jc);av_packet_free(&jp);
    return result;
}

// Out of Windows power throttling (EcoQoS): as a hidden child process this process otherwise lands on the efficiency
// cores while the operator works in another program. 2026-12-03, 4K50: picture conversion 3.8 instead of 1.5 ms,
// the receiver fell behind the stream and lost data before the decoder.
static void noPowerThrottling(){
    PROCESS_POWER_THROTTLING_STATE s{};s.Version=PROCESS_POWER_THROTTLING_CURRENT_VERSION;
    s.ControlMask=PROCESS_POWER_THROTTLING_EXECUTION_SPEED|0x4/*IGNORE_TIMER_RESOLUTION*/;s.StateMask=0;
    SetProcessInformation(GetCurrentProcess(),ProcessPowerThrottling,&s,sizeof s);
}

int main(int,char**){
    crash::install();   // a native crash writes its cause to stderr (ERROR line), see crash_report.h
    av_log_set_level(AV_LOG_ERROR);
    noPowerThrottling();
    // The arguments as UTF-8 from the wide command line: test chart texts and OMT names may hold any character.
    std::vector<std::string> a;
    {
        int n=0;LPWSTR* w=CommandLineToArgvW(GetCommandLineW(),&n);
        for(int i=1;w&&i<n;++i){int len=WideCharToMultiByte(CP_UTF8,0,w[i],-1,nullptr,0,nullptr,nullptr);std::string s(size_t(len>0?len-1:0),'\0');if(len>1)WideCharToMultiByte(CP_UTF8,0,w[i],-1,s.data(),len,nullptr,nullptr);a.push_back(std::move(s));}
        if(w)LocalFree(w);
    }
    for(size_t i=1;i+1<a.size();++i)if(a[i]=="--preview-map"){openPreviewControl(a[i+1]);a.erase(a.begin()+i,a.begin()+i+2);break;}
    try{
        if(a.empty()||a[0]=="--version"){std::cout<<SENDER_VERSION<<"\n";return 0;}
        if(a[0]=="--list-sdi"){listSdi();return 0;}
        if(a[0]=="--list-ndi"){std::ostringstream o;o<<'[';bool first=true;for(auto& s:ndi::sources(3000)){if(!first)o<<',';first=false;o<<jsonStr(s);}o<<']';std::cout<<o.str()<<"\n";return 0;}
        if(a[0]=="--list-omt"){std::ostringstream o;o<<'[';bool first=true;for(auto& s:omtSources(3000)){if(!first)o<<',';first=false;o<<jsonStr(s);}o<<']';std::cout<<o.str()<<"\n";return 0;}
        if(a[0]=="--probe"){probe();return 0;}
        if(a[0]=="--send"){
            _setmode(_fileno(stdout),_O_BINARY);
            std::string source;std::vector<TileConfig> tiles;ChartSetup chart;
            for(size_t i=1;i+1<a.size();i+=2){const auto& k=a[i];const auto& v=a[i+1];
                if(k=="--source")source=v;else if(k=="--stream")tiles.push_back(parseTile(v));
                else if(k=="--chart-format")chart.format=v;else if(k=="--chart-title")chart.title=v;else if(k=="--chart-subtitle")chart.subtitle=v;
                else if(k=="--chart-feed")chart.feed=v;else if(k=="--chart-program")chart.program=v;else if(k=="--chart-speech")chart.speech=v;
                else if(k=="--chart-track"){ // N=WAV, N 3..16
                    const auto eq=v.find('=');const int n=eq==std::string::npos?0:std::atoi(v.substr(0,eq).c_str());
                    if(n<3||n>16)throw std::runtime_error("--chart-track needs N=WAV with N 3..16");
                    chart.track[n-1]=v.substr(eq+1);}
                else throw std::runtime_error("unknown argument "+k);}
            if(source.empty()||tiles.empty())throw std::runtime_error("--send needs --source and at least one --stream");
            return send(source,tiles,chart);
        }
        if(a[0]=="--receive"){
            _setmode(_fileno(stdout),_O_BINARY);
            std::vector<std::string> cands;std::string out="none",omtName="FastVideo Sender";
            for(size_t i=1;i+1<a.size();i+=2){if(a[i]=="--decoder"){std::stringstream ss(a[i+1]);std::string c;while(std::getline(ss,c,','))if(!c.empty())cands.push_back(c);}else if(a[i]=="--out")out=a[i+1];else if(a[i]=="--omt-name")omtName=a[i+1];else if(a[i]=="--sound")soundPick=a[i+1];else throw std::runtime_error("unknown argument "+a[i]);}
            if(cands.empty()||cands.back()!="software")cands.push_back("software");
            return receive(cands,out,omtName);
        }
        std::cerr<<"unknown command\n";return 2;
    }catch(const std::exception& e){std::cerr<<"ERROR "<<e.what()<<"\n";return 1;}
}
