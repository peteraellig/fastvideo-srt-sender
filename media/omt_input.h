// OMT source as the input of send tiles ("omt:HOST (name)").
// omt_receive delivers decoded UYVY pictures and 48 kHz planar float sound, the same frame shape the
// SDI input produces, so the frame is handed on unchanged. The send loop copies it at once, before the
// next omt_receive call makes the data invalid.
// While the source is missing, read() returns nothing; the status line then shows "no signal" and the
// library connects by itself as soon as the source appears again. Only a connection that falls silent without being
// closed (WiFi, cable pulled, power cut) it takes for open for good: after 3 s without anything the receiver is made
// anew, then every 10 s, as in ndi_input.h.
#pragma once

// Lists the OMT sources the discovery finds. The first call only starts the discovery, so it asks again
// for up to `waitMs` and stops once the list stayed the same for half a second.
static std::vector<std::string> omtSources(int waitMs){
    auto read=[]{int count=0;char** list=omt_discovery_getaddresses(&count);std::vector<std::string> out;
        for(int i=0;i<count;++i)if(list&&list[i])out.push_back(list[i]);std::sort(out.begin(),out.end());return out;};
    auto found=read();const auto end=std::chrono::steady_clock::now()+std::chrono::milliseconds(waitMs);
    auto steadySince=std::chrono::steady_clock::now();
    while(std::chrono::steady_clock::now()<end){
        std::this_thread::sleep_for(std::chrono::milliseconds(250));
        auto now=read();
        if(now!=found){found=std::move(now);steadySince=std::chrono::steady_clock::now();}
        else if(!found.empty()&&std::chrono::steady_clock::now()-steadySince>=std::chrono::milliseconds(500))break;
    }
    return found;
}

class OmtInput:public MediaInput {
    omt_receive_t* handle=nullptr;
    std::string address;
    bool warnedVideo=false,warnedAudio=false,announced=false;
    using Clock=std::chrono::steady_clock;
    Clock::time_point heard=Clock::now(),made=heard;bool got=false,silent=false;
    std::thread closing; // ends the old receiver, so that the new one does not wait for it
    void connect(){
        handle=omt_receive_create(address.c_str(),static_cast<OMTFrameType>(OMTFrameType_Video|OMTFrameType_Audio),
                                  OMTPreferredVideoFormat_UYVY,OMTReceiveFlags_None);made=Clock::now();
        if(!handle)throw std::runtime_error("the OMT receiver could not start");}
    void alive(){heard=Clock::now();got=true;if(silent){silent=false;std::cerr<<"OMT_INPUT is back\n";}}
    void reviveIfSilent(){
        const auto now=Clock::now();
        if(!got||now-heard<std::chrono::seconds(3)||(silent&&now-made<std::chrono::seconds(10)))return;
        if(!silent){silent=true;std::cerr<<"OMT_INPUT nothing for 3 s: connecting anew until it is back\n";}
        if(closing.joinable())closing.join();
        closing=std::thread([old=handle]{omt_receive_destroy(old);});handle=nullptr;
        connect();}
public:
    explicit OmtInput(std::string source):address(std::move(source)){
        if(address.empty())throw std::runtime_error("OMT input needs a source name");
        connect();
        std::cerr<<"OMT_INPUT address="<<address<<"\n";
    }
    ~OmtInput(){if(closing.joinable())closing.join();if(handle)omt_receive_destroy(handle);}
    std::string name()const override{return "OMT "+address;}
    InputTraffic traffic()override{return {};}
    OMTMediaFrame* read(int ms)override{
        reviveIfSilent();
        const auto end=std::chrono::steady_clock::now()+std::chrono::milliseconds(ms);
        for(;;){
            const int left=int(std::chrono::duration_cast<std::chrono::milliseconds>(end-std::chrono::steady_clock::now()).count());
            if(left<=0)return nullptr;
            OMTMediaFrame* f=omt_receive(handle,static_cast<OMTFrameType>(OMTFrameType_Video|OMTFrameType_Audio),left);
            if(!f)return nullptr;
            if(f->Type==OMTFrameType_Video||f->Type==OMTFrameType_Audio)alive();
#ifdef FVS_TEST_CLOCK_JUMP
            // Test build only: FVS_JUMP=after_s:back_s:a|av sets the source clock back like vMix did on 2026-12-01.
            {static const auto start=std::chrono::steady_clock::now();static double after=-1,back=0;static bool video=false;
             if(after<0){after=1e9;if(const char* e=std::getenv("FVS_JUMP")){double a=0,b=0;char w[4]{};if(std::sscanf(e,"%lf:%lf:%3s",&a,&b,w)>=2){after=a;back=b;video=std::string(w)=="av";}}}
             if(std::chrono::duration<double>(std::chrono::steady_clock::now()-start).count()>after&&(f->Type==OMTFrameType_Audio||video))
                 f->Timestamp-=int64_t(back*1e7);}
            // FVS_DRIFT=ppm: the sound stamps run faster than the samples.
            if(f->Type==OMTFrameType_Audio)if(const char* e=std::getenv("FVS_DRIFT")){static const int64_t first=f->Timestamp;
                f->Timestamp+=int64_t(double(f->Timestamp-first)*std::atof(e)/1e6);}
#endif
            if(f->Type==OMTFrameType_Video){
                if(f->Codec!=OMTCodec_UYVY||!f->Data||f->Width<16||f->Height<16||f->Stride<f->Width*2||f->FrameRateN<=0||f->FrameRateD<=0){
                    if(!warnedVideo){warnedVideo=true;std::cerr<<"OMT_INPUT unusable picture codec="<<f->Codec<<" "<<f->Width<<"x"<<f->Height<<"\n";}
                    continue;
                }
                if(!announced){announced=true;std::cerr<<"OMT_INPUT picture "<<f->Width<<"x"<<f->Height<<" "<<f->FrameRateN<<"/"<<f->FrameRateD
                    <<((f->Flags&OMTVideoFlags_Interlaced)?" interlaced":" progressive")<<"\n";}
                return f;
            }
            if(f->Type==OMTFrameType_Audio){
                if(f->Codec!=OMTCodec_FPA1||f->SampleRate!=48000||f->Channels<1||f->SamplesPerChannel<1||!f->Data||
                   f->DataLength<int64_t(f->SamplesPerChannel)*f->Channels*4){
                    if(!warnedAudio){warnedAudio=true;std::cerr<<"OMT_INPUT unusable sound codec="<<f->Codec<<" rate="<<f->SampleRate<<" channels="<<f->Channels<<"\n";}
                    continue;
                }
                return f;
            }
        }
    }
};
