// NDI source as the input of send tiles ("ndi:HOST (name)"), 0.2.7.
// Delivers the same frame shape as the OMT input (UYVY pictures, 48 kHz planar float sound in an OMTMediaFrame), so the
// send loop does not need to know where a frame came from. The send loop copies a frame at once; the NDI frame is
// freed at the next read().
// - Interlaced: NDI may send two field frames (type 2 then 3); they are woven back into one full picture, as the SDI
//   Converter does. Without allowing fields the SDK would deinterlace.
// - Sources with alpha come as BGRA; they are turned into UYVY on the CPU (expensive at 4K, logged once).
// - NDI sound has 1.0 at +4 dBu, 20 dB below full scale: divided by 10 so the levels match OMT and SDI.
// - A connection that falls silent without being closed (camera on WiFi, cable pulled, power cut) looks open for good, and
//   the runtime waits on it for ever. After 3 s without anything the receiver is made anew, then every 10 s.
// - Time: the sender's NDI timecode (100 ns) is the clock shared by its pictures and sound.
#pragma once

class NdiInput:public MediaInput {
    void* handle=nullptr;
    std::string address;
    ndi::VideoFrame held{};bool holding=false;
    std::vector<uint8_t> firstField,woven,converted;int firstWidth=0,firstHeight=0;int64_t firstTime=0;
    std::vector<float> sound;
    SwsContext* bgra=nullptr;
    OMTMediaFrame frame{};
    using Clock=std::chrono::steady_clock;
    Clock::time_point heard=Clock::now(),made=heard;bool got=false,silent=false;int light=-1;
    std::thread closing; // ends the old receiver, so that the new one does not wait for it
    void connect(){
        ndi::RecvSettings settings{{address.c_str(),nullptr},ndi::colorFormatUyvyBgra,ndi::bandwidthHighest,true,"FastVideo"};
#ifdef FVS_TEST_NDI_URL
        // Test build only: FVS_NDI_URL=host:port instead of the search, to go through a proxy that falls silent.
        settings.source.url=std::getenv("FVS_NDI_URL");
#endif
        handle=ndi::runtime().recvCreate(&settings);made=Clock::now();
        if(!handle)throw std::runtime_error("the NDI receiver could not start");}
    void alive(){heard=Clock::now();got=true;if(silent){silent=false;std::cerr<<"NDI_INPUT is back\n";}}
    void reviveIfSilent(){
        const auto now=Clock::now();
#ifdef FVS_TEST_NDI_URL
        if(std::getenv("FVS_NDI_OLD"))return;
#endif
        if(!got||now-heard<std::chrono::seconds(3)||(silent&&now-made<std::chrono::seconds(10)))return;
        if(!silent){silent=true;std::cerr<<"NDI_INPUT nothing for 3 s: connecting anew until it is back\n";}
        if(closing.joinable())closing.join();
        closing=std::thread([old=handle]{ndi::runtime().recvDestroy(old);});handle=nullptr;
        connect();if(light>0)setLight();}
    void setLight(){const ndi::TallyState t{light==2,light==1};ndi::runtime().recvTally(handle,&t);}
    bool announced=false,warnedVideo=false,warnedAudio=false,warnedAlpha=false;
    void release(){if(holding){ndi::runtime().freeVideo(handle,&held);holding=false;}}
    static int64_t clock(int64_t timecode){
        if(timecode>0&&timecode!=INT64_MAX)return timecode;
        return int64_t(std::chrono::duration_cast<std::chrono::microseconds>(std::chrono::steady_clock::now().time_since_epoch()).count())*10;}
    OMTMediaFrame* picture(const uint8_t* data,int width,int height,int stride,int rateN,int rateD,bool interlaced,int64_t time){
        if(!announced){announced=true;std::cerr<<"NDI_INPUT picture "<<width<<"x"<<height<<" "<<rateN<<"/"<<rateD<<(interlaced?" interlaced":" progressive")<<"\n";}
        frame={};frame.Type=OMTFrameType_Video;frame.Codec=OMTCodec_UYVY;frame.Width=width;frame.Height=height;frame.Stride=stride;
        frame.Flags=interlaced?OMTVideoFlags_Interlaced:OMTVideoFlags_None;frame.FrameRateN=rateN;frame.FrameRateD=rateD;
        frame.Timestamp=time;frame.Data=const_cast<uint8_t*>(data);frame.DataLength=stride*height;
        return &frame;}
public:
    explicit NdiInput(std::string source):address(std::move(source)){
        if(address.empty())throw std::runtime_error("NDI input needs a source name");
        ndi::Runtime& rt=ndi::runtime();
        connect();
        std::cerr<<"NDI_INPUT address="<<address<<" runtime="<<rt.version()<<"\n";
    }
    ~NdiInput(){release();if(closing.joinable())closing.join();if(handle)ndi::runtime().recvDestroy(handle);if(bgra)sws_freeContext(bgra);}
    std::string name()const override{return "NDI "+address;}
    InputTraffic traffic()override{return {};}
    // Tally light of the camera: 0 off, 1 preview, 2 program. BirdDog X1 Ultra: only taken from a receiver that also
    // gets the picture, as this one does; "Onboard Tally" must be on in the camera.
    void tally(int v){light=v;setLight();std::cerr<<"NDI_TALLY "<<(v==2?"program":v==1?"preview":"off")<<"\n";}
    OMTMediaFrame* read(int ms)override{
        release();
        reviveIfSilent();
        ndi::Runtime& rt=ndi::runtime();
        const auto end=std::chrono::steady_clock::now()+std::chrono::milliseconds(ms);
        for(;;){
            const int left=int(std::chrono::duration_cast<std::chrono::milliseconds>(end-std::chrono::steady_clock::now()).count());
            if(left<=0)return nullptr;
            ndi::VideoFrame v{};ndi::AudioFrame a{};
            const int type=rt.recvCapture(handle,&v,&a,nullptr,uint32_t(left));
            if(type==1||type==2)alive();
            if(type==1){
                const bool uyvy=v.fourcc==ndi::fourccUyvy,alpha=v.fourcc==ndi::fourccBgra||v.fourcc==ndi::fourccBgrx;
                if(!v.data||v.width<16||v.height<8||v.rateN<=0||v.rateD<=0||!(uyvy||alpha)||v.stride<v.width*(uyvy?2:4)){
                    if(!warnedVideo){warnedVideo=true;std::cerr<<"NDI_INPUT unusable picture fourcc="<<v.fourcc<<" "<<v.width<<"x"<<v.height<<"\n";}
                    rt.freeVideo(handle,&v);continue;}
                const uint8_t* data=v.data;int stride=v.stride;
                if(alpha){ // sources with alpha: BGRA -> UYVY on the CPU
                    if(!warnedAlpha){warnedAlpha=true;std::cerr<<"NDI_INPUT source sends BGRA (alpha): converted to UYVY on the CPU\n";}
                    bgra=sws_getCachedContext(bgra,v.width,v.height,AV_PIX_FMT_BGRA,v.width,v.height,AV_PIX_FMT_UYVY422,SWS_POINT,nullptr,nullptr,nullptr);
                    if(!bgra){rt.freeVideo(handle,&v);continue;}
                    converted.resize(size_t(v.width)*2*v.height);const uint8_t* src[4]={v.data};int ss[4]={v.stride};uint8_t* dst[4]={converted.data()};int ds[4]={v.width*2};
                    sws_scale(bgra,src,ss,0,v.height,dst,ds);data=converted.data();stride=v.width*2;}
                if(v.formatType==2||v.formatType==3){ // one field: keep the first, weave when its partner comes
                    const size_t row=size_t(v.width)*2;
                    if(v.formatType==2){firstField.resize(row*v.height);
                        for(int y=0;y<v.height;++y)std::memcpy(firstField.data()+y*row,data+size_t(y)*stride,row);
                        firstWidth=v.width;firstHeight=v.height;firstTime=clock(v.timecode);rt.freeVideo(handle,&v);continue;}
                    if(firstWidth!=v.width||firstHeight!=v.height){rt.freeVideo(handle,&v);continue;} // second field without its partner
                    woven.resize(row*v.height*2);
                    for(int y=0;y<v.height;++y){std::memcpy(woven.data()+size_t(2*y)*row,firstField.data()+y*row,row);
                        std::memcpy(woven.data()+size_t(2*y+1)*row,data+size_t(y)*stride,row);}
                    firstHeight=0;const int w=v.width,h=v.height*2,rn=v.rateN,rd=v.rateD;rt.freeVideo(handle,&v);
                    return picture(woven.data(),w,h,int(row),rn,rd,true,firstTime);}
                if(alpha){const int w=v.width,h=v.height,rn=v.rateN,rd=v.rateD,ft=v.formatType;const int64_t tc=clock(v.timecode);rt.freeVideo(handle,&v);
                    return picture(data,w,h,stride,rn,rd,ft==0,tc);}
                held=v;holding=true; // the picture stays valid until the next read()
                return picture(v.data,v.width,v.height,v.stride,v.rateN,v.rateD,v.formatType==0,clock(v.timecode));
            }
            if(type==2){
                const bool ok=a.data&&a.sampleRate==48000&&a.channels>=1&&a.channels<=32&&a.samples>=1&&a.samples<=24000&&a.channelStride>=a.samples*4;
                if(!ok){if(!warnedAudio){warnedAudio=true;std::cerr<<"NDI_INPUT unusable sound rate="<<a.sampleRate<<" channels="<<a.channels<<"\n";}
                    rt.freeAudio(handle,&a);continue;}
                const int n=a.samples,c=a.channels,step=a.channelStride/4;sound.resize(size_t(n)*c);
                for(int ch=0;ch<c;++ch){const float* x=a.data+size_t(ch)*step;float* y=sound.data()+size_t(ch)*n;for(int i=0;i<n;++i)y[i]=x[i]*(1.0f/ndi::audioGain);}
                const int64_t tc=clock(a.timecode);rt.freeAudio(handle,&a);
                frame={};frame.Type=OMTFrameType_Audio;frame.Codec=OMTCodec_FPA1;frame.Timestamp=tc;frame.SampleRate=48000;frame.Channels=c;
                frame.SamplesPerChannel=n;frame.Data=sound.data();frame.DataLength=n*c*4;
                return &frame;
            }
            if(type==0)return nullptr; // nothing within the time
            if(type==4)std::this_thread::sleep_for(std::chrono::milliseconds(10)); // connection lost: no busy loop until it is back
        }
    }
};
