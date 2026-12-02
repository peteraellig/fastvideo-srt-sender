// FastVideo Sender media process.
//
//   sender-media.exe --version
//   sender-media.exe --list-sdi                     JSON list of DeckLink devices
//   sender-media.exe --list-omt                     JSON list of OMT sources ("HOST (name)"), takes up to 3 s
//   sender-media.exe --probe                        JSON: which encoders open, keep CBR, how many sessions
//   sender-media.exe --send --source sdi:1|"omt:HOST (name)"|chart [--chart-format 1080i50 --chart-title T --chart-subtitle S --chart-feed F --chart-program P --chart-speech WAV] --stream ch=1,enc=h264_nvenc,w=1920,h=1080,kbps=8000,audio=1 [--stream ...]
//
//   sender-media.exe --receive --decoder cuda,d3d11va,qsv,software [--out none|sdi:N|omt] [--omt-name NAME]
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
#include "cpu_convert.h"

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
};
#include "sdi_input.h"
#include "omt_input.h"
#include "chart_input.h"

// ---- output pipe ----
static std::mutex outMutex;
static std::mutex logMutex;
// One log line at a time: several worker threads write to stderr.
#define LOG(x) do{std::ostringstream logLine_;logLine_<<x<<'\n';std::lock_guard logLock_(logMutex);std::cerr<<logLine_.str();std::cerr.flush();}while(0)
static std::atomic<bool> running{true};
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
struct EncoderSpec {std::string name;int width,height,n,d,kbps;std::string preset="p4";AVBufferRef* gpuFrames=nullptr;bool cbr=true;};
static bool isNvenc(const std::string& n){return n.find("_nvenc")!=std::string::npos;}
static bool isQsv(const std::string& n){return n.find("_qsv")!=std::string::npos;}

// Opens a video encoder for strict CBR. Every option must be taken by the encoder: a leftover option means the
// encoder does not know it, and then CBR is not guaranteed, so that counts as a failure.
static AVCodecContext* openVideoEncoder(const EncoderSpec& s,std::string& err){
    const AVCodec* codec=avcodec_find_encoder_by_name(s.name.c_str());
    if(!codec){err="encoder not in this FFmpeg build";return nullptr;}
    AVCodecContext* c=avcodec_alloc_context3(codec);
    const void* formats=nullptr;int count=0;AVPixelFormat pix=AV_PIX_FMT_YUV420P;
    if(avcodec_get_supported_config(c,codec,AV_CODEC_CONFIG_PIX_FORMAT,0,&formats,&count)>=0&&formats){
        auto list=(const AVPixelFormat*)formats;bool nv12=false,yuv=false;for(int i=0;i<count;++i){if(list[i]==AV_PIX_FMT_NV12)nv12=true;if(list[i]==AV_PIX_FMT_YUV420P)yuv=true;}
        pix=nv12?AV_PIX_FMT_NV12:(yuv?AV_PIX_FMT_YUV420P:list[0]);
    }
    if(s.gpuFrames){pix=AV_PIX_FMT_D3D11;c->hw_frames_ctx=av_buffer_ref(s.gpuFrames);}
    c->width=s.width;c->height=s.height;c->pix_fmt=pix;c->time_base={s.d,s.n};c->framerate={s.n,s.d};
    int64_t rate=int64_t(s.kbps)*1000;c->bit_rate=rate;c->rc_max_rate=rate;c->rc_min_rate=s.cbr?rate:0;c->rc_buffer_size=int(rate/10); // 100 ms: a key picture may not take much longer on the paced wire than others
    c->gop_size=int(std::lround(double(s.n)/s.d));c->max_b_frames=0;c->thread_count=0;c->flags|=AV_CODEC_FLAG_LOW_DELAY;
    c->color_primaries=AVCOL_PRI_BT709;c->color_trc=AVCOL_TRC_BT709;c->colorspace=AVCOL_SPC_BT709;c->color_range=AVCOL_RANGE_MPEG;
    if(!s.cbr&&isQsv(s.name))c->rc_max_rate=rate*12/10; // QSV takes equal rates as CBR
    AVDictionary* o=nullptr;
    if(isNvenc(s.name)){av_dict_set(&o,"preset",s.preset.c_str(),0);av_dict_set(&o,"tune","ull",0);av_dict_set(&o,"rc",s.cbr?"cbr":"vbr",0);av_dict_set(&o,"zerolatency","1",0);av_dict_set(&o,"rc-lookahead","0",0);av_dict_set(&o,"forced-idr","1",0);av_dict_set(&o,"delay","0",0);}
    else if(isQsv(s.name)){av_dict_set(&o,"preset","veryfast",0);av_dict_set(&o,"async_depth","1",0);if(s.name=="h264_qsv")av_dict_set(&o,"look_ahead","0",0);}
    else if(s.name=="libopenh264"){av_dict_set(&o,"rc_mode","bitrate",0);av_dict_set(&o,"allow_skip_frames","0",0);}
    else if(s.name=="libkvazaar"){av_dict_set(&o,"kvazaar-params","preset=ultrafast",0);}
    int r=avcodec_open2(c,codec,&o);
    if(r>=0&&av_dict_count(o)>0){AVDictionaryEntry* e=av_dict_get(o,"",nullptr,AV_DICT_IGNORE_SUFFIX);err=std::string("encoder ignores option ")+(e?e->key:"?");av_dict_free(&o);avcodec_free_context(&c);return nullptr;}
    av_dict_free(&o);
    if(r<0){err=averr(r);avcodec_free_context(&c);return nullptr;}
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
    TsMux(int channel,std::atomic<uint64_t>* counter,AVCodecContext* video,const std::vector<AVCodecContext*>& audio,int64_t muxrate):ch(channel),bytes(counter){
        int r=avformat_alloc_output_context2(&fmt,nullptr,"mpegts",nullptr);if(r<0||!fmt)throw std::runtime_error("mpegts muxer: "+averr(r));
        constexpr int size=1316*4;auto buffer=(uint8_t*)av_malloc(size);
        fmt->pb=avio_alloc_context(buffer,size,1,this,nullptr,&TsMux::writeTs,nullptr);fmt->flags|=AVFMT_FLAG_CUSTOM_IO|AVFMT_FLAG_FLUSH_PACKETS;
        // Same as the Bridge's SRT output: no extra mux delay, headers repeated for callers that join late.
        fmt->max_delay=0;
        // Clean interleaving stays (video waits for audio); this only caps the wait if audio stops altogether.
        fmt->max_interleave_delta=500000;
        vs=avformat_new_stream(fmt,nullptr);avcodec_parameters_from_context(vs->codecpar,video);vs->time_base={1,90000};
        for(auto* a:audio){AVStream* s=avformat_new_stream(fmt,nullptr);avcodec_parameters_from_context(s->codecpar,a);s->time_base={1,90000};as.push_back(s);}
        AVDictionary* o=nullptr;av_dict_set(&o,"mpegts_flags","resend_headers",0);av_dict_set(&o,"flush_packets","1",0);
        // True CBR on the wire: the muxer fills with null packets up to a fixed transport rate, so a black or still
        // picture does not make the stream smaller (encoders do not pad by themselves).
        if(muxrate>0)av_dict_set_int(&o,"muxrate",muxrate,0);
        r=avformat_write_header(fmt,&o);av_dict_free(&o);if(r<0){close();throw std::runtime_error("mpegts header: "+averr(r));}
    }
    ~TsMux(){if(fmt){av_write_trailer(fmt);}close();}
    void close(){if(fmt){if(fmt->pb){av_freep(&fmt->pb->buffer);avio_context_free(&fmt->pb);}avformat_free_context(fmt);fmt=nullptr;}}
    // track -1 = picture, otherwise the sound track
    void write(AVPacket* p,AVRational from,int track){
        AVStream* st=track<0?vs:track<int(as.size())?as[size_t(track)]:nullptr;if(!st)return;p->stream_index=st->index;av_packet_rescale_ts(p,from,st->time_base);
        int r=av_interleaved_write_frame(fmt,p);if(r<0)LOG("MUX_ERROR ch="<<ch<<" "<<averr(r));
    }
};

// ---- one tile: scale, encode, mux ----
struct TileConfig {int ch=1;std::string enc="h264_nvenc";int width=0,height=0,kbps=8000;std::vector<std::pair<int,int>> tracks{{0,1}};int audioKbps=192; // each track: left and right input channel (0-based)
    std::string preset="p4";bool cbr=true;};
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
    std::unique_ptr<gpu::Scaler> scaler;bool gpuBroken=false; // GPU path (NVENC); broken = it failed once, stay on the CPU
    std::atomic<bool> ready{false}; // encoder open: from now on a skipped picture counts as dropped
    int64_t lastPts=INT64_MIN,videoShift=0; // videoShift: frames added to the source clock since it jumped back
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
    void closeAll(){ready=false;mux.reset();if(venc)avcodec_free_context(&venc);for(auto& t:sound){avcodec_free_context(&t.enc);av_frame_free(&t.frame);}sound.clear();interlaceMark.reset();cpuScaler.reset();cpuSameSize=false;scaler.reset();onGpu=false;av_frame_free(&vf);key={};outW=outH=0;lastPts=INT64_MIN;videoShift=0;audioPts=AV_NOPTS_VALUE;audioShift=0;}
    void run(){
        for(;;){Shared p;{std::unique_lock l(m);cv.wait(l,[this]{return stop||!q.empty();});if(stop)return;p=std::move(q.front());q.pop_front();}
            try{if(p->frame.Type==OMTFrameType_Video)video(*p);else audio(*p);}
            catch(const std::exception& e){setError(e.what());closeAll();std::this_thread::sleep_for(std::chrono::milliseconds(500));}
        }
    }
    void open(const OMTMediaFrame& f){
        closeAll();key={f.Width,f.Height,f.FrameRateN,f.FrameRateD,bool(f.Flags&OMTVideoFlags_Interlaced)};
        outW=(cfg.width>0?std::min(cfg.width,f.Width):f.Width)&~1;outH=(cfg.height>0?std::min(cfg.height,f.Height):f.Height)&~1;
        // Interlaced source at a lower resolution: use the first field only (no comb in the smaller picture).
        // At full size the woven frames are kept as they are.
        fieldMode=key.i&&outH!=f.Height;
        std::string err;
        EncoderSpec spec{cfg.enc,outW,outH,f.FrameRateN,f.FrameRateD,cfg.kbps,cfg.preset};spec.cbr=cfg.cbr;
        if(isNvenc(cfg.enc)&&!gpuBroken){
            try{
                scaler=std::make_unique<gpu::Scaler>(gpu::Device::get(),f.Width,f.Height,fieldMode,key.i&&!fieldMode,outW,outH);
                spec.gpuFrames=scaler->frames;venc=openVideoEncoder(spec,err);
                if(!venc)throw std::runtime_error(err);
                onGpu=true;
            }catch(const std::exception& e){LOG("GPU_PATH_OFF ch="<<cfg.ch<<" "<<e.what());scaler.reset();spec.gpuFrames=nullptr;gpuBroken=true;}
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
        mux=std::make_unique<TsMux>(cfg.ch,&bytes,venc,soundEncoders,muxrate);
        {std::lock_guard l(errMutex);error.clear();}
        ready=true;
        LOG("TILE_OPEN ch="<<cfg.ch<<" enc="<<cfg.enc<<" "<<outW<<"x"<<outH<<" "<<f.FrameRateN<<"/"<<f.FrameRateD<<(key.i?" interlaced":"")<<(fieldMode?" field":"")<<" kbps="<<cfg.kbps<<(onGpu?" path=gpu preset="+cfg.preset:std::string(" path=cpu")));
    }
    void drain(AVCodecContext* c,int track){
        for(;;){int r=avcodec_receive_packet(c,pkt);if(r==AVERROR(EAGAIN)||r==AVERROR_EOF)return;if(r<0)throw std::runtime_error("encode: "+averr(r));
            if(track<0&&interlaceMark){
                const ilace::Bytes marked=interlaceMark->apply(pkt->data,size_t(pkt->size));
                AVPacket* m=av_packet_alloc();if(av_new_packet(m,int(marked.size()))<0){av_packet_free(&m);throw std::runtime_error("packet memory");}
                std::memcpy(m->data,marked.data(),marked.size());av_packet_copy_props(m,pkt);mux->write(m,c->time_base,track);av_packet_free(&m);
            }else mux->write(pkt,c->time_base,track);
            av_packet_unref(pkt);}
    }
    void video(const InputPacket& p){
        auto& f=p.frame;Key k{f.Width,f.Height,f.FrameRateN,f.FrameRateD,bool(f.Flags&OMTVideoFlags_Interlaced)};
        if(!venc||!(k==key))open(f);
        auto t0=std::chrono::steady_clock::now();
        // A source may set its clock back (vMix did on 2026-12-01 when a source was switched, on all outputs at once).
        // Then the time line goes on from the last picture; a small step back only moves this one picture as before.
        const int64_t src=(int64_t)std::llround(double(f.Timestamp)*f.FrameRateN/(double(f.FrameRateD)*1e7));int64_t pts=src+videoShift;
        if(lastPts!=INT64_MIN&&pts<=lastPts){if(lastPts-pts>int64_t(f.FrameRateN/f.FrameRateD))videoShift=lastPts+1-src;pts=lastPts+1;}
        lastPts=pts;
        std::unique_ptr<AVFrame,void(*)(AVFrame*)> hwFrame(nullptr,[](AVFrame* x){av_frame_free(&x);});
        AVFrame* picture=vf;
        if(scaler){
            std::shared_ptr<gpu::Picture> uploaded;
            {std::lock_guard l(p.gpuSlot->m);
             if(!p.gpuSlot->picture)p.gpuSlot->picture=gpu::Device::get()->upload(p.video.data(),f.Stride,f.Width,f.Height);
             uploaded=p.gpuSlot->picture;}
            hwFrame.reset(av_frame_alloc());scaler->convert(*uploaded,hwFrame.get());picture=hwFrame.get();
        }else{
            if(av_frame_make_writable(vf)<0)throw std::runtime_error("frame not writable");
            const int stride=fieldMode?f.Stride*2:f.Stride;
            if(cpuSameSize)cpuc::uyvyTo420(p.video.data(),stride,vf,key.i&&!fieldMode);
            else cpuScaler->scale(p.video.data(),stride,vf);
        }
        auto t1=std::chrono::steady_clock::now();
        picture->pts=pts;
        int r=avcodec_send_frame(venc,picture);if(r<0)throw std::runtime_error("send frame: "+averr(r));drain(venc,-1);
        auto us=[](auto a,auto b){return uint64_t(std::chrono::duration_cast<std::chrono::microseconds>(b-a).count());};
        prepareUs+=us(t0,t1);encodeUs+=us(t0,std::chrono::steady_clock::now());++encodeCount;++frames;
    }
    void audio(const InputPacket& p){
        if(sound.empty()||!mux)return; // no video yet: nothing to sync to
        auto& f=p.frame;int n=f.SamplesPerChannel,channels=f.Channels;if(n<=0)return;
        int64_t ts=int64_t(std::llround(double(f.Timestamp)*48000/1e7))+audioShift;
        // Start, or a gap/jump of more than 100 ms: restart the audio clock at this packet. A jump back (the source set
        // its clock back, see video()) goes on where the stream stands: the muxer refuses every sound packet with an
        // earlier time, until the source clock is back where it was – on 2026-12-01 that took 8.5 minutes.
        if(audioPts==AV_NOPTS_VALUE||std::llabs(ts-audioNextTs)>4800){
            for(auto& t:sound){t.left.clear();t.right.clear();}
            if(audioPts!=AV_NOPTS_VALUE&&ts<audioNextTs){audioShift+=audioNextTs-ts;ts=audioNextTs;}
            audioPts=ts;}
        audioNextTs=ts+n;
        const float* data=p.audio.data();
        // A channel the input does not have stays silent.
        auto append=[&](std::vector<float>& to,int channel){if(channel<channels)to.insert(to.end(),data+size_t(channel)*n,data+size_t(channel)*n+n);else to.insert(to.end(),size_t(n),0.f);};
        for(size_t k=0;k<sound.size();++k){append(sound[k].left,cfg.tracks[k].first);append(sound[k].right,cfg.tracks[k].second);}
        const int fs=sound[0].enc->frame_size;
        while(int(sound[0].left.size())>=fs){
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
        if(k=="ch")t.ch=std::stoi(v);else if(k=="enc")t.enc=v;else if(k=="w")t.width=std::stoi(v);else if(k=="h")t.height=std::stoi(v);else if(k=="kbps")t.kbps=std::stoi(v);else if(k=="audio"){t.tracks.clear();std::stringstream list(v);std::string one;while(std::getline(list,one,'/')){auto colon=one.find(':');if(colon==std::string::npos)throw std::runtime_error("invalid audio track "+one);t.tracks.push_back({std::stoi(one.substr(0,colon)),std::stoi(one.substr(colon+1))});}}else if(k=="abitrate")t.audioKbps=std::stoi(v);else if(k=="cbr")t.cbr=v!="0";else if(k=="preset"&&v.size()==2&&v[0]=='p'&&v[1]>='1'&&v[1]<='7')t.preset=v;}
    if(t.ch<1||t.ch>8||t.kbps<300||t.kbps>100000||t.tracks.size()>8||t.audioKbps<64||t.audioKbps>384)throw std::runtime_error("invalid --stream "+s);
    return t;
}
static int send(const std::string& source,const std::vector<TileConfig>& tiles,const ChartSetup& chart){
    std::unique_ptr<MediaInput> input;std::string sourceName;
    if(source=="chart"){input=std::make_unique<ChartInput>(chart);sourceName=input->name();}
    else if(source.rfind("sdi:",0)==0){int port=std::stoi(source.substr(4));input=std::make_unique<SdiInput>(port);
        auto all=sdiDevices();sourceName=port>=1&&port<=int(all.size())?sdiName(all[port-1]):source;}
    else if(source.rfind("omt:",0)==0){input=std::make_unique<OmtInput>(source.substr(4));sourceName=input->name();}
    else throw std::runtime_error("unknown source "+source);
    std::vector<std::unique_ptr<TileWorker>> workers;for(auto& t:tiles)workers.push_back(std::make_unique<TileWorker>(t));
    PreviewWorker preview;
    std::thread stdinReader([]{std::string line;while(std::getline(std::cin,line)){if(line=="quit")break;}running=false;});stdinReader.detach();
    auto lastVideo=std::chrono::steady_clock::now()-std::chrono::seconds(10);auto lastStatus=std::chrono::steady_clock::now();
    int w=0,h=0,n=0,d=1;bool inter=false;uint64_t videoFrames=0,lastFrames=0;
    float peak[32]={};int soundChannels=0; // highest level of each input channel since the last status
    // Pictures lost while a tile starts are not interesting: after 5 s without a new one the count starts at zero.
    // Without such a pause the count stays as it is (a real problem).
    struct DropCount{uint64_t seen=0,base=0;int quiet=0;bool settled=false;};std::vector<DropCount> drops(workers.size());
    while(running){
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
            for(auto& wk:workers)wk->push(shared);
            if(f->Type==OMTFrameType_Video)preview.offer(shared);
        }
        auto now=std::chrono::steady_clock::now();
        if(now-lastStatus>=std::chrono::seconds(1)){
            double secs=std::chrono::duration<double>(now-lastStatus).count();lastStatus=now;bool signal=now-lastVideo<std::chrono::milliseconds(500);
            std::ostringstream o;o<<"{\"source\":"<<jsonStr(source)<<",\"name\":"<<jsonStr(sourceName)<<",\"signal\":"<<(signal?"true":"false")
              <<",\"width\":"<<w<<",\"height\":"<<h<<",\"rate_n\":"<<n<<",\"rate_d\":"<<d<<",\"interlaced\":"<<(inter?"true":"false")<<",\"fps\":"<<std::lround(double(videoFrames-lastFrames)/secs*10)/10.0<<",\"levels\":[";
            for(int c=0;c<soundChannels;++c){if(c)o<<',';o<<(peak[c]>0.00001f?std::lround(20*std::log10(peak[c])):-100);peak[c]=0;}
            o<<"],\"tiles\":[";
            lastFrames=videoFrames;
            for(size_t i=0;i<workers.size();++i){auto& wk=*workers[i];if(i)o<<',';uint64_t cnt=wk.encodeCount.exchange(0),us=wk.encodeUs.exchange(0),prep=wk.prepareUs.exchange(0);
                auto& dc=drops[i];uint64_t raw=wk.dropped.load();
                if(!dc.settled){if(cnt&&raw==dc.seen)++dc.quiet;else dc.quiet=0;dc.seen=raw;if(dc.quiet>=5){dc.settled=true;dc.base=raw;LOG("TILE_SETTLED ch="<<wk.config().ch<<" start_drops="<<raw);}}
                o<<"{\"ch\":"<<wk.config().ch<<",\"enc\":"<<jsonStr(wk.config().enc)<<",\"out\":"<<jsonStr(wk.outName())<<",\"frames\":"<<wk.frames.load()<<",\"dropped\":"<<(raw-dc.base)<<",\"start_drops\":"<<(dc.settled?dc.base:raw)<<",\"settled\":"<<(dc.settled?"true":"false")
                 <<",\"encode_ms\":"<<(cnt?std::lround(double(us)/cnt/100)/10.0:0)<<",\"prepare_ms\":"<<(cnt?std::lround(double(prep)/cnt/100)/10.0:0)<<",\"path\":"<<(wk.onGpu?"\"gpu\"":"\"cpu\"")<<",\"bytes\":"<<wk.bytes.load()<<",\"error\":"<<jsonStr(wk.lastError())<<'}';}
            o<<"]}";emitJson(3,0,o.str());
        }
    }
    workers.clear();
    return 0;
}

// ---- receive: MPEG-TS on stdin -> demux -> decode -> output (SDI / OMT) + preview JPEG + status ----
// The controller (Go) is the SRT caller and pipes the TS bytes in.
#include "audio_join.h"
#include "receive_out.h"
static std::atomic<uint64_t> stdinBytes{0};
static int stdinRead(void*,uint8_t* buf,int size){
    DWORD n=0;HANDLE h=GetStdHandle(STD_INPUT_HANDLE);
    if(!ReadFile(h,buf,DWORD(size),&n,nullptr)||n==0)return AVERROR_EOF;
    stdinBytes+=n;return int(n);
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
        AVBufferRef* dev=nullptr;int r=av_hwdevice_ctx_create(&dev,t,nullptr,nullptr,0);
        if(r<0){err=averr(r);avcodec_free_context(&c);return nullptr;}
        c->hw_device_ctx=dev;if(cand!="qsv"){c->opaque=(void*)intptr_t(hwPix(t));c->get_format=pickFormat;}
    }else{c->thread_type=FF_THREAD_SLICE;c->thread_count=0;} // slice threads: no frame delay
    int r=avcodec_open2(c,codec,nullptr);if(r<0){err=averr(r);avcodec_free_context(&c);return nullptr;}
    return c;
}
static std::string fpsText(double v){return std::to_string(std::lround(v*10)/10.0);}
static int receive(const std::vector<std::string>& cands,const std::string& outSpec,const std::string& omtName){
    std::mutex tm;std::string codecName,decoderName,audioName;
    ComScope com;std::unique_ptr<rx::Output> output;
    if(outSpec.rfind("sdi:",0)==0)output=std::make_unique<rx::SdiPlayout>(std::stoi(outSpec.substr(4)));
    else if(outSpec=="omt")output=std::make_unique<rx::OmtPlayout>(omtName);
    std::mutex om; // output->status() is read by the status thread
    std::atomic<int> interlaceBy{0}; // 1 = standard signalling, 2 = FastVideo marker only, 3 = both
    std::atomic<uint64_t> soundBlocks{0};std::atomic<int64_t> convertUs{0},convertCount{0};
    std::atomic<int> w{0},h{0},rn{0},rd{1};std::atomic<bool> inter{false};
    std::atomic<uint64_t> frames{0},errors{0};std::atomic<int64_t> lastFrameMs{-100000};
    auto nowMs=[]{return int64_t(std::chrono::duration_cast<std::chrono::milliseconds>(std::chrono::steady_clock::now().time_since_epoch()).count());};
    std::thread status([&]{
        uint64_t last=0;auto t0=std::chrono::steady_clock::now();
        while(running){
            for(int i=0;i<10&&running;++i)std::this_thread::sleep_for(std::chrono::milliseconds(100));
            auto now=std::chrono::steady_clock::now();double secs=std::chrono::duration<double>(now-t0).count();t0=now;
            uint64_t f=frames.load();double fps=secs>0?double(f-last)/secs:0;last=f;
            std::string outJson="null";if(output){std::lock_guard l(om);outJson=output->status();}
            const int64_t cn=convertCount.exchange(0),cu=convertUs.exchange(0);
            std::ostringstream o;{std::lock_guard l(tm);
            o<<"{\"signal\":"<<(nowMs()-lastFrameMs<700?"true":"false")<<",\"width\":"<<w<<",\"height\":"<<h<<",\"rate_n\":"<<rn<<",\"rate_d\":"<<rd<<",\"interlaced\":"<<(inter?"true":"false")
             <<",\"fps\":"<<fpsText(fps)<<",\"codec\":"<<jsonStr(codecName)<<",\"decoder\":"<<jsonStr(decoderName)<<",\"audio\":"<<jsonStr(audioName)<<",\"frames\":"<<f<<",\"errors\":"<<errors.load()<<",\"interlace_by\":"<<interlaceBy.load()<<",\"sound_blocks\":"<<soundBlocks.load()<<",\"convert_ms\":"<<(cn?std::lround(double(cu)/cn/100)/10.0:0)<<",\"output\":"<<outJson<<"}";}
            emitJson(3,0,o.str());
        }
    });
    // preview encoder (384x216 JPEG, 12.5 per second)
    const int PW=384,PH=216;AVCodecContext* jc=nullptr;AVFrame* jf=nullptr;SwsContext* jsws=nullptr;AVPacket* jp=av_packet_alloc();
    {const AVCodec* mj=avcodec_find_encoder(AV_CODEC_ID_MJPEG);jc=avcodec_alloc_context3(mj);jc->width=PW;jc->height=PH;jc->pix_fmt=AV_PIX_FMT_YUVJ420P;jc->time_base={1,5};jc->flags|=AV_CODEC_FLAG_QSCALE;jc->global_quality=FF_QP2LAMBDA*6;
     if(avcodec_open2(jc,mj,nullptr)<0)avcodec_free_context(&jc);else{jf=av_frame_alloc();jf->format=jc->pix_fmt;jf->width=PW;jf->height=PH;av_frame_get_buffer(jf,0);}}
    int64_t lastPreview=0;int result=0;
    try{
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
        // Sound is only decoded when an output needs it: one decoder per AAC track, several tracks joined (vMix: 4x stereo).
        std::vector<int> audioStreams;std::vector<AVCodecContext*> audioDec;AudioJoin join;
        if(output){
            for(unsigned i=0;i<fmt->nb_streams;++i){auto ap=fmt->streams[i]->codecpar;
                if(ap->codec_type!=AVMEDIA_TYPE_AUDIO||ap->codec_id!=AV_CODEC_ID_AAC)continue;
                const AVCodec* a=avcodec_find_decoder(ap->codec_id);if(!a)continue;AVCodecContext* c=avcodec_alloc_context3(a);avcodec_parameters_to_context(c,ap);c->pkt_timebase=fmt->streams[i]->time_base;
                if(avcodec_open2(c,a,nullptr)<0){avcodec_free_context(&c);LOG("AUDIO_DECODER_FAIL stream "<<i);continue;}
                audioStreams.push_back(int(i));audioDec.push_back(c);}
            join.setTracks(int(audioStreams.size()));
        }
        auto handSound=[&](std::vector<float>& planar,int count,int channels,int64_t time,int rate){std::lock_guard l(om);output->sound(planar,count,channels,time,rate);++soundBlocks;};
        AVFrame* audioFrame=av_frame_alloc();std::vector<float> planar;
        auto audioPacket=[&](size_t track,AVPacket* packet){
            AVCodecContext* c=audioDec[track];if(avcodec_send_packet(c,packet)<0)return;
            while(avcodec_receive_frame(c,audioFrame)>=0){
                const int n=audioFrame->nb_samples,channels=audioFrame->ch_layout.nb_channels;
                if(audioFrame->format==AV_SAMPLE_FMT_FLTP&&n>0&&channels>0&&channels<=32&&audioFrame->best_effort_timestamp!=AV_NOPTS_VALUE){
                    const int64_t time=av_rescale_q(audioFrame->best_effort_timestamp,c->pkt_timebase,AVRational{1,10000000});
                    planar.resize(size_t(n)*channels);for(int ch=0;ch<channels;++ch)std::memcpy(planar.data()+size_t(ch)*n,audioFrame->extended_data[ch],size_t(n)*4);
                    if(audioDec.size()==1)handSound(planar,n,channels,time,audioFrame->sample_rate);
                    else join.push(int(track),planar,n,channels,time,audioFrame->sample_rate,handSound);
                }
                av_frame_unref(audioFrame);
            }
        };
        std::vector<uint8_t> uyvy;SwsContext* outSws=nullptr;rx::Rate outRate;if(fr.num>0&&fr.den>0)outRate={fr.num,fr.den};int64_t previousTime=-1;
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
        while(running){
            r=av_read_frame(fmt,pkt);if(r<0)break;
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
            int s=avcodec_send_packet(dec,pkt);av_packet_unref(pkt);
            // Joined in the middle of a picture group: until the next key frame the decoder has no SPS/PPS and refuses
            // packets as invalid data. Those counted as decoder failures and moved a working hardware decoder to the next
            // candidate (2026-12-01: cuda -> d3d11va -> qsv -> restart). Before the first picture they count 1/15 now.
            if(s<0&&s!=AVERROR(EAGAIN)){++errors;if(gotFrame||s!=AVERROR_INVALIDDATA||++joinRefused%15==0)++badPackets;}
            // A hardware decoder that never delivers a picture: move on to the next candidate.
            if(!gotFrame&&(badPackets>=5||++silentPackets>=200)){badPackets=silentPackets=joinRefused=0;if(!openNext())throw std::runtime_error("no decoder produces pictures: "+derr);continue;}
            while(avcodec_receive_frame(dec,fr1)>=0){
                gotFrame=true;++frames;lastFrameMs=nowMs();w=fr1->width;h=fr1->height;
                // Interlaced: as the stream says (H.264 picture timing), or by the marker of a FastVideo sender.
                const bool flagged=(fr1->flags&AV_FRAME_FLAG_INTERLACED)!=0;markedInterlaced=false;
                for(int k=0;k<fr1->nb_side_data;++k){const AVFrameSideData* sd=fr1->side_data[k];if(sd->type==AV_FRAME_DATA_SEI_UNREGISTERED&&sd->size>=18&&!std::memcmp(sd->data,ilace::uuid,16))markedInterlaced=true;}
                const bool isInterlaced=flagged||markedInterlaced;inter=isInterlaced;interlaceBy=flagged?(markedInterlaced?3:1):(markedInterlaced?2:0);
                bool hw=fr1->hw_frames_ctx!=nullptr;
                {std::lock_guard l(tm);if(!hw&&decoderName!="software"&&hwType(decoderName)!=AV_HWDEVICE_TYPE_NONE)decoderName="software";}
                int64_t t=nowMs();
                const int gap=previewGapMs();const bool previewDue=jc&&gap>0&&t-lastPreview>=gap;
                AVFrame* use=fr1;
                if(hw&&(previewDue||output)){av_frame_unref(sw);if(av_hwframe_transfer_data(sw,fr1,0)<0){++errors;av_frame_unref(fr1);continue;}
                    sw->color_range=fr1->color_range;use=sw;}
                if(output&&fr1->best_effort_timestamp!=AV_NOPTS_VALUE){
                    const auto c0=std::chrono::steady_clock::now();
                    const int64_t time=av_rescale_q(fr1->best_effort_timestamp,vs->time_base,AVRational{1,10000000});
                    rx::Rate found;if(previousTime>=0&&rx::nearestRate(time-previousTime,found))outRate=found;previousTime=time;
                    const int ow=use->width&~1,oh=use->height&~1;const bool il=isInterlaced;
                    if(use->format==AV_PIX_FMT_NV12)rx::toUyvy(use->data[0],use->linesize[0],use->data[1],use->linesize[1],nullptr,0,true,il,ow,oh,uyvy);
                    else if(use->format==AV_PIX_FMT_YUV420P||use->format==AV_PIX_FMT_YUVJ420P)rx::toUyvy(use->data[0],use->linesize[0],use->data[1],use->linesize[1],use->data[2],use->linesize[2],false,il,ow,oh,uyvy);
                    else{ // for example 10 bit
                        outSws=sws_getCachedContext(outSws,ow,oh,AVPixelFormat(use->format),ow,oh,AV_PIX_FMT_UYVY422,SWS_POINT,nullptr,nullptr,nullptr);
                        if(outSws){uyvy.resize(size_t(ow)*2*oh);uint8_t* dst[4]={uyvy.data()};int ds[4]={ow*2};sws_scale(outSws,use->data,use->linesize,0,oh,dst,ds);}}
                    convertUs+=std::chrono::duration_cast<std::chrono::microseconds>(std::chrono::steady_clock::now()-c0).count();++convertCount;
                    if(uyvy.size()==size_t(ow)*2*oh){std::lock_guard l(om);output->picture(uyvy,ow,oh,outRate,il,time);}
                }
                if(previewDue){lastPreview=t;
                    jsws=sws_getCachedContext(jsws,use->width,use->height,AVPixelFormat(use->format),PW,PH,AV_PIX_FMT_YUVJ420P,SWS_FAST_BILINEAR,nullptr,nullptr,nullptr);
                    if(jsws){auto cs=sws_getCoefficients(use->height>=720?SWS_CS_ITU709:SWS_CS_ITU601);sws_setColorspaceDetails(jsws,cs,use->color_range==AVCOL_RANGE_JPEG?1:0,cs,1,0,1<<16,1<<16);
                        av_frame_make_writable(jf);sws_scale(jsws,use->data,use->linesize,0,use->height,jf->data,jf->linesize);jf->pts++;
                        if(avcodec_send_frame(jc,jf)>=0)while(avcodec_receive_packet(jc,jp)==0){emit(2,0,jp->data,size_t(jp->size));av_packet_unref(jp);}}
                }
                av_frame_unref(fr1);
            }
        }
        av_packet_free(&pkt);av_frame_free(&fr1);av_frame_free(&sw);if(dec)avcodec_free_context(&dec);
        av_frame_free(&audioFrame);for(auto& c:audioDec)avcodec_free_context(&c);if(outSws)sws_freeContext(outSws);
    }catch(const EndedWithoutData& e){LOG("ENDED "<<e.what());}
    catch(const std::exception& e){LOG("ERROR "<<e.what());result=1;}
    running=false;status.join();
    if(jsws)sws_freeContext(jsws);av_frame_free(&jf);avcodec_free_context(&jc);av_packet_free(&jp);
    return result;
}

int main(int,char**){
    av_log_set_level(AV_LOG_ERROR);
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
            for(size_t i=1;i+1<a.size();i+=2){if(a[i]=="--decoder"){std::stringstream ss(a[i+1]);std::string c;while(std::getline(ss,c,','))if(!c.empty())cands.push_back(c);}else if(a[i]=="--out")out=a[i+1];else if(a[i]=="--omt-name")omtName=a[i+1];else throw std::runtime_error("unknown argument "+a[i]);}
            if(cands.empty()||cands.back()!="software")cands.push_back("software");
            return receive(cands,out,omtName);
        }
        std::cerr<<"unknown command\n";return 2;
    }catch(const std::exception& e){std::cerr<<"ERROR "<<e.what()<<"\n";return 1;}
}
