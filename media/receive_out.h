// Outputs of the receiver: SDI (sdi_out.h, from the SRT Bridge) or OMT. The decoder thread hands in decoded
// pictures (system memory) and sound with the time stamps of the stream.
#pragma once
#include <emmintrin.h>
#include <algorithm>
#include <atomic>
#include <chrono>
#include <cstdlib>
#include <memory>
#include <mutex>
#include <stdexcept>
#include <string>
#include <thread>
#include <vector>
#include "libomt.h"
#include "sdi_out.h"
#include "ndi_runtime.h"

namespace rx {

// 4:2:0 -> UYVY, rows without gaps. interleaved: NV12 (u = UV plane, v unused), otherwise separate U and V planes.
// Interlaced 4:2:0 keeps the colour lines of each field apart.
inline void toUyvy(const uint8_t* luma,int lumaStride,const uint8_t* u,int uStride,const uint8_t* v,int vStride,bool interleaved,
                   bool interlaced,int w,int h,std::vector<uint8_t>& out){
    out.resize(size_t(w)*2*h);
    for(int y=0;y<h;++y){
        const int c=std::min(interlaced?(((y>>2)<<1)|(y&1)):(y>>1),h/2-1);
        const uint8_t* yy=luma+size_t(y)*lumaStride;const uint8_t* cu=u+size_t(c)*uStride;const uint8_t* cv=interleaved?nullptr:v+size_t(c)*vStride;
        uint8_t* d=out.data()+size_t(y)*w*2;int x=0;
        for(;x+16<=w;x+=16){
            const __m128i l=_mm_loadu_si128((const __m128i*)(yy+x));
            const __m128i uv=interleaved?_mm_loadu_si128((const __m128i*)(cu+x))
                :_mm_unpacklo_epi8(_mm_loadl_epi64((const __m128i*)(cu+x/2)),_mm_loadl_epi64((const __m128i*)(cv+x/2)));
            _mm_storeu_si128((__m128i*)(d+x*2),_mm_unpacklo_epi8(uv,l));
            _mm_storeu_si128((__m128i*)(d+x*2+16),_mm_unpackhi_epi8(uv,l));
        }
        for(;x+1<w;x+=2){d[x*2]=interleaved?cu[x]:cu[x/2];d[x*2+1]=yy[x];d[x*2+2]=interleaved?cu[x+1]:cv[x/2];d[x*2+3]=yy[x+1];}
    }
}

struct Rate {int n=50,d=1;};
// The nearest broadcast frame rate for the distance between two pictures (100 ns), as in the SRT Bridge.
inline bool nearestRate(int64_t distance,Rate& rate){
    static const Rate known[]={{24000,1001},{24,1},{25,1},{30000,1001},{30,1},{50,1},{60000,1001},{60,1}};
    for(const Rate& r:known){const int64_t e=10000000LL*r.d/r.n;if(distance>e-e/200&&distance<e+e/200){rate=r;return true;}}
    return false;
}

class Output {
public:
    virtual ~Output()=default;
    virtual void picture(const std::vector<uint8_t>& uyvy,int width,int height,Rate rate,bool interlaced,int64_t time)=0;
    virtual void sound(std::vector<float>& planar,int count,int channels,int64_t time,int sampleRate)=0;
    // JSON object for the status line
    virtual std::string status()=0;
    // NV12 in one piece (Y plane, then the UV plane right after it, stride = width): outputs that take it skip the UYVY conversion
    virtual bool takesNv12() const {return false;}
    virtual void pictureNv12(const uint8_t*,int,int,Rate,int64_t){}
};

class SdiPlayout:public Output {
    int port;std::unique_ptr<sdi::Output> out;std::string failure;
public:
    explicit SdiPlayout(int portNumber,int bufferFrames=3):port(portNumber){
        auto all=sdi::devices();
        if(port<1||port>int(all.size()))failure="there is no SDI port "+std::to_string(port);
        else out=std::make_unique<sdi::Output>(sdi::deviceKey(all[size_t(port-1)],port-1),bufferFrames);
    }
    void picture(const std::vector<uint8_t>& uyvy,int w,int h,Rate r,bool i,int64_t time)override{if(out)out->picture(uyvy,w,h,r.n,r.d,i,time);}
    void sound(std::vector<float>& planar,int count,int channels,int64_t time,int rate)override{if(out)out->sound(planar,count,channels,time,rate);}
    std::string status()override{
        std::string mode,problem=failure;sdi::Output::Status s;
        if(out){s=out->status();mode=s.mode;problem=s.problem;}
        auto& c=s.counters;
        return "{\"kind\":\"sdi\",\"target\":"+sdiJson("SDI "+std::to_string(port))+",\"mode\":"+sdiJson(mode)+",\"problem\":"+sdiJson(problem)+
               ",\"late\":"+std::to_string(c.late)+",\"dropped\":"+std::to_string(c.dropped)+",\"repeated\":"+std::to_string(c.repeated)+",\"black\":"+std::to_string(c.black)+
               ",\"silent\":"+std::to_string(c.silent)+",\"resyncs\":"+std::to_string(c.resyncs)+",\"sound_wait_ms\":"+std::to_string(c.waitMs)+"}";
    }
};

class OmtPlayout:public Output {
    std::string name,address;omt_send_t* handle=nullptr;
    std::chrono::steady_clock::time_point nextTry{},created{};std::string problem="starting";
    uint64_t pictures=0,errors=0;
    Rate last;int width=0,height=0;
    static std::string lower(std::string t){for(auto& c:t)c=char(std::tolower((unsigned char)c));return t;}
    // Never go on air under a name somebody else already uses (as the SRT Bridge does). Does not wait: the first
    // call starts the discovery, 2.5 s later the answer is used.
    bool ready(){
        if(handle)return true;
        const auto now=std::chrono::steady_clock::now();
        int count=0;
        if(nextTry==std::chrono::steady_clock::time_point{}){omt_discovery_getaddresses(&count);nextTry=now+std::chrono::milliseconds(2500);problem="checking whether the name is free";}
        if(now<nextTry)return false;
        char** list=omt_discovery_getaddresses(&count);
        for(int i=0;i<count;++i){if(!list[i])continue;const std::string a=list[i];const auto open=a.find(" ("),close=a.rfind(')');
            if(open!=std::string::npos&&close!=std::string::npos&&close>open&&lower(a.substr(open+2,close-open-2))==lower(name)){
                problem="the OMT name \""+name+"\" is already in use ("+a+")";nextTry=now+std::chrono::seconds(2);return false;}}
        handle=omt_send_create(name.c_str(),OMTQuality_Default);
        if(!handle){problem="the OMT sender could not start";nextTry=now+std::chrono::seconds(2);return false;}
        char buffer[1024]{};omt_send_getaddress(handle,buffer,sizeof buffer);address=buffer;problem.clear();return true;
    }
public:
    explicit OmtPlayout(std::string senderName):name(std::move(senderName)){}
    ~OmtPlayout()override{if(handle)omt_send_destroy(handle);}
    void picture(const std::vector<uint8_t>& uyvy,int w,int h,Rate r,bool interlaced,int64_t time)override{
        if(!ready())return;
        // omt_send works on the data during the call: no copy of the picture first (4K: 16 MB per picture, 0.2.5)
        width=w;height=h;last=r;
        OMTMediaFrame f{};f.Type=OMTFrameType_Video;f.Codec=OMTCodec_UYVY;f.Width=w;f.Height=h;f.Stride=w*2;f.Flags=interlaced?OMTVideoFlags_Interlaced:OMTVideoFlags_None;
        f.FrameRateN=r.n;f.FrameRateD=r.d;f.AspectRatio=16.0f/9;f.ColorSpace=OMTColorSpace_BT709;f.Timestamp=time;f.Data=const_cast<uint8_t*>(uyvy.data());f.DataLength=int(uyvy.size());
        if(omt_send(handle,&f)<0)++errors;else ++pictures;
    }
    bool takesNv12() const override{return true;}
    void pictureNv12(const uint8_t* nv12,int w,int h,Rate r,int64_t time)override{
        if(!ready())return;
        width=w;height=h;last=r;
        OMTMediaFrame f{};f.Type=OMTFrameType_Video;f.Codec=OMTCodec_NV12;f.Width=w;f.Height=h;f.Stride=w;f.Flags=OMTVideoFlags_None;
        f.FrameRateN=r.n;f.FrameRateD=r.d;f.AspectRatio=16.0f/9;f.ColorSpace=OMTColorSpace_BT709;f.Timestamp=time;f.Data=const_cast<uint8_t*>(nv12);f.DataLength=w*h*3/2;
        if(omt_send(handle,&f)<0)++errors;else ++pictures;
    }
    void sound(std::vector<float>& planar,int count,int channels,int64_t time,int rate)override{
        if(!handle)return;
        OMTMediaFrame f{};f.Type=OMTFrameType_Audio;f.Codec=OMTCodec_FPA1;f.Timestamp=time;f.SampleRate=rate;f.Channels=channels;f.SamplesPerChannel=count;f.Data=planar.data();f.DataLength=count*channels*4;
        if(omt_send(handle,&f)<0)++errors;
    }
    std::string status()override{
        std::string mode;if(width){mode=std::to_string(width)+"x"+std::to_string(height)+" "+std::to_string(std::lround(double(last.n)/last.d*100)/100.0).substr(0,5)+" fps";}
        return "{\"kind\":\"omt\",\"target\":"+sdiJson(address.empty()?name:address)+",\"mode\":"+sdiJson(mode)+",\"problem\":"+sdiJson(problem)+
               ",\"connections\":"+std::to_string(handle?omt_send_connections(handle):0)+",\"pictures\":"+std::to_string(pictures)+",\"errors\":"+std::to_string(errors)+"}";
    }
};

// NDI output (0.2.7), the counterpart of OmtPlayout: either OMT or NDI per receiving tile, never both (NDI compresses
// on the CPU, at 4K a noticeable load). NV12 is handed over as it is (progressive), interlaced pictures as woven UYVY.
// Sound goes out multiplied by 10: NDI has 1.0 at +4 dBu, 20 dB below full scale.
class NdiPlayout:public Output {
    std::string name,address;void* handle=nullptr;void* finder=nullptr;
    std::chrono::steady_clock::time_point nextTry{};std::string problem="starting";
    uint64_t pictures=0;Rate last;int width=0,height=0;std::vector<float> scaled;
    static std::string lower(std::string t){for(auto& c:t)c=char(std::tolower((unsigned char)c));return t;}
    // As with OMT: never go on air under a name another NDI sender already uses. The first call starts the search,
    // 2.5 s later the answer is used.
    bool ready(){
        if(handle)return true;
        const auto now=std::chrono::steady_clock::now();
        try{
            ndi::Runtime& rt=ndi::runtime();
            if(!finder){ndi::FindSettings fs{true,nullptr,nullptr};finder=rt.findCreate(&fs);nextTry=now+std::chrono::milliseconds(2500);problem="checking whether the name is free";return false;}
            if(now<nextTry)return false;
            uint32_t count=0;const ndi::Source* list=rt.findSources(finder,&count);
            for(uint32_t i=0;i<count;++i){if(!list[i].name)continue;const std::string a=list[i].name;const auto open=a.find(" ("),close=a.rfind(')');
                if(open!=std::string::npos&&close!=std::string::npos&&close>open&&lower(a.substr(open+2,close-open-2))==lower(name)){
                    problem="the NDI name \""+name+"\" is already in use ("+a+")";nextTry=now+std::chrono::seconds(2);return false;}}
            rt.findDestroy(finder);finder=nullptr;
            ndi::SendSettings ss{name.c_str(),nullptr,false,false};
            handle=rt.sendCreate(&ss);
            if(!handle){problem="the NDI sender could not start";nextTry=now+std::chrono::seconds(2);return false;}
            if(const ndi::Source* s=rt.sendSource(handle);s&&s->name)address=s->name;
            problem.clear();return true;
        }catch(const std::exception& e){problem=e.what();nextTry=now+std::chrono::seconds(10);return false;}
    }
    void video(const uint8_t* data,uint32_t fourcc,int w,int h,int stride,Rate r,bool interlaced,int64_t time){
        if(!ready())return;
        width=w;height=h;last=r;
        ndi::VideoFrame f{};f.width=w;f.height=h;f.fourcc=fourcc;f.rateN=r.n;f.rateD=r.d;f.aspect=16.0f/9;f.formatType=interlaced?0:1;
        f.timecode=time;f.data=const_cast<uint8_t*>(data);f.stride=stride;f.timestamp=0;
        ndi::runtime().sendVideo(handle,&f);++pictures; // synchronous: the data may change after the call
    }
public:
    explicit NdiPlayout(std::string senderName):name(std::move(senderName)){}
    ~NdiPlayout()override{try{if(handle)ndi::runtime().sendDestroy(handle);if(finder)ndi::runtime().findDestroy(finder);}catch(...){}}
    void picture(const std::vector<uint8_t>& uyvy,int w,int h,Rate r,bool interlaced,int64_t time)override{video(uyvy.data(),ndi::fourccUyvy,w,h,w*2,r,interlaced,time);}
    bool takesNv12() const override{return true;}
    void pictureNv12(const uint8_t* nv12,int w,int h,Rate r,int64_t time)override{video(nv12,ndi::fourccNv12,w,h,w,r,false,time);}
    void sound(std::vector<float>& planar,int count,int channels,int64_t time,int rate)override{
        if(!handle)return;
        scaled.resize(planar.size());for(size_t i=0;i<planar.size();++i)scaled[i]=planar[i]*ndi::audioOutGain;
        ndi::AudioFrame f{};f.sampleRate=rate;f.channels=channels;f.samples=count;f.timecode=time;f.data=scaled.data();f.channelStride=count*4;f.timestamp=0;
        ndi::runtime().sendAudio(handle,&f);
    }
    std::string status()override{
        std::string mode;if(width){mode=std::to_string(width)+"x"+std::to_string(height)+" "+std::to_string(std::lround(double(last.n)/last.d*100)/100.0).substr(0,5)+" fps";}
        int connections=0;if(handle){try{connections=ndi::runtime().sendConnections(handle,0);}catch(...){}}
        return "{\"kind\":\"ndi\",\"target\":"+sdiJson(address.empty()?name:address)+",\"mode\":"+sdiJson(mode)+",\"problem\":"+sdiJson(problem)+
               ",\"connections\":"+std::to_string(connections)+",\"pictures\":"+std::to_string(pictures)+",\"errors\":0}";
    }
};
}
