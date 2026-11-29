// DeckLink input from FastVideo Native (adapted from SDI Converter 2). Streamer change: only a busy CAPTURE direction blocks (full duplex, as in the Bridge).
#pragma once
#include <atlbase.h>
#pragma warning(disable:4192)
#include "decklink_import.h"
#include "low_latency_queue.h"
#include "sdi_driver.h"
#include <mutex>

inline void sdiCheck(HRESULT result,const char* action){if(FAILED(result))throw std::runtime_error(std::string(action)+" HRESULT="+std::to_string((unsigned)result));}
struct ComScope{ComScope(){sdiCheck(CoInitializeEx(nullptr,COINIT_MULTITHREADED),"COM init");}~ComScope(){CoUninitialize();}};
inline std::string sdiUtf8(BSTR text){if(!text)return {};int n=WideCharToMultiByte(CP_UTF8,0,text,SysStringLen(text),nullptr,0,nullptr,nullptr);std::string out(n,'\0');WideCharToMultiByte(CP_UTF8,0,text,SysStringLen(text),out.data(),n,nullptr,nullptr);return out;}
inline std::string sdiJson(const std::string& value){std::string out="\"";const char hex[]="0123456789abcdef";for(unsigned char c:value){if(c=='"'||c=='\\'){out+='\\';out+=char(c);}else if(c<32){out+="\\u00";out+=hex[c>>4];out+=hex[c&15];}else out+=char(c);}return out+'"';}
inline std::vector<CComPtr<IDeckLink>> sdiDevices(){CComPtr<IDeckLinkIterator> it;sdiCheck(it.CoCreateInstance(__uuidof(CDeckLinkIterator)),"DeckLink enumeration");std::vector<CComPtr<IDeckLink>> out;for(;;){CComPtr<IDeckLink> d;if(it->Next(&d)!=S_OK)break;out.push_back(d);}return out;}
inline std::string sdiName(IDeckLink* device){CComBSTR name;sdiCheck(device->GetDisplayName(&name),"DeckLink name");return sdiUtf8(name);}
inline std::string sdiKey(IDeckLink* device,int index){CComPtr<IDeckLinkProfileAttributes> a;__int64 id=0;if(SUCCEEDED(device->QueryInterface(__uuidof(IDeckLinkProfileAttributes),(void**)&a))&&a->GetInt(BMDDeckLinkPersistentID,&id)==S_OK)return "persistent-"+std::to_string(id);return "index-"+std::to_string(index);}
inline bool sdiCapable(IDeckLink* d){CComPtr<IDeckLinkProfileAttributes> a;__int64 support=0;return SUCCEEDED(d->QueryInterface(__uuidof(IDeckLinkProfileAttributes),(void**)&a))&&SUCCEEDED(a->GetInt(BMDDeckLinkVideoIOSupport,&support))&&(support&bmdDeviceSupportsCapture);}
inline bool sdiBusy(IDeckLink* d,__int64& busy){CComPtr<IDeckLinkStatus> s;return SUCCEEDED(d->QueryInterface(__uuidof(IDeckLinkStatus),(void**)&s))&&s->GetInt(bmdDeckLinkStatusBusy,&busy)==S_OK;}
inline void listSdi(){ComScope scope;{CComPtr<IDeckLinkIterator> probe;HRESULT hr=probe.CoCreateInstance(__uuidof(CDeckLinkIterator));if(sdiDriverMissing(hr)){std::cout<<"[]\n";return;}}auto all=sdiDevices();std::cout<<'[';for(size_t i=0;i<all.size();++i){if(i)std::cout<<',';__int64 busy=0;bool known=sdiBusy(all[i],busy);std::cout<<"{\"port\":"<<i+1<<",\"name\":"<<sdiJson(sdiName(all[i]))<<",\"key\":"<<sdiJson(sdiKey(all[i],int(i)))<<",\"capture\":"<<(sdiCapable(all[i])?"true":"false")<<",\"busy\":"<<(known?std::to_string(busy):"null")<<'}';}std::cout<<"]\n";}

struct SdiMode{BMDDisplayMode id=bmdModeUnknown;int width=0,height=0,n=0,d=1;bool interlaced=false;};
inline SdiMode sdiMode(IDeckLinkDisplayMode* m){SdiMode mode;mode.id=m->GetDisplayMode();mode.width=m->GetWidth();mode.height=m->GetHeight();__int64 duration=0,scale=0;sdiCheck(m->GetFrameRate(&duration,&scale),"SDI frame rate");mode.n=int(scale);mode.d=int(duration);auto dominance=m->GetFieldDominance();mode.interlaced=dominance==bmdUpperFieldFirst||dominance==bmdLowerFieldFirst;if(dominance==bmdLowerFieldFirst)throw std::runtime_error("Lower-field-first SDI is not supported for HD input");VideoFormat{mode.width,mode.height,mode.n,mode.d,mode.interlaced}.validate();return mode;}
class SdiCapture:public IDeckLinkInputCallback_v14_2_1 {
    std::atomic<ULONG> refs{1};
    IDeckLinkInput_v14_2_1* input;
    std::mutex stateMutex;
    SdiMode mode;
    const int audioChannels;
    bool rebase=false;
    int64_t offset=0,lastEnd=-1;
    std::string failure;
public:
    LowLatencyQueue<InputPacket> queue{std::chrono::milliseconds(100)};
    std::atomic<uint64_t> videoBytes{0},audioBytes{0},formatChanges{0};
    SdiCapture(IDeckLinkInput_v14_2_1* i,SdiMode m,int channels):input(i),mode(m),audioChannels(channels){}
    void fail(const std::string& s){{std::lock_guard lock(stateMutex);failure=s;}queue.close();}
    void check(){std::lock_guard lock(stateMutex);if(!failure.empty())throw std::runtime_error(failure);}
    HRESULT STDMETHODCALLTYPE QueryInterface(REFIID iid,void** result)override{if(!result)return E_POINTER;*result=nullptr;if(iid==IID_IUnknown||iid==__uuidof(IDeckLinkInputCallback_v14_2_1)){*result=static_cast<IDeckLinkInputCallback_v14_2_1*>(this);AddRef();return S_OK;}return E_NOINTERFACE;}
    ULONG STDMETHODCALLTYPE AddRef()override{return ++refs;}
    ULONG STDMETHODCALLTYPE Release()override{auto n=--refs;if(!n)delete this;return n;}
    HRESULT STDMETHODCALLTYPE VideoInputFormatChanged(_BMDVideoInputFormatChangedEvents,IDeckLinkDisplayMode* next,_BMDDetectedVideoInputFormatFlags)override{
        try{if(!next)return S_OK;auto m=sdiMode(next);{std::lock_guard lock(stateMutex);if(m.id==mode.id)return S_OK;}
            sdiCheck(input->PauseStreams(),"Pause SDI");sdiCheck(input->EnableVideoInput(m.id,bmdFormat8BitYUV,bmdVideoInputEnableFormatDetection),"Change SDI format");sdiCheck(input->FlushStreams(),"Flush SDI");queue.clearAll();{std::lock_guard lock(stateMutex);mode=m;rebase=true;}++formatChanges;sdiCheck(input->StartStreams(),"Restart SDI");
        }catch(const std::exception& e){fail(e.what());}catch(...){fail("Unknown SDI format callback failure");}return S_OK;
    }
    HRESULT STDMETHODCALLTYPE VideoInputFrameArrived(IDeckLinkVideoInputFrame_v14_2_1* video,IDeckLinkAudioInputPacket* audio)override{
        try{
            if(video&&!(video->GetFlags()&bmdFrameHasNoInputSource)){
                void* data=nullptr;__int64 t=0,duration=0;sdiCheck(video->GetBytes(&data),"SDI video bytes");sdiCheck(video->GetStreamTime(&t,&duration,10000000),"SDI video clock");
                InputPacket p;auto& f=p.frame;f.Type=OMTFrameType_Video;f.Codec=OMTCodec_UYVY;f.Width=video->GetWidth();f.Height=video->GetHeight();f.Stride=video->GetRowBytes();
                if(!data||duration<=0||f.Width<2||f.Width>3840||f.Height<1||f.Height>2160||f.Stride<f.Width*2||f.Stride>65536)throw std::runtime_error("Invalid SDI capture buffer");
                {std::lock_guard lock(stateMutex);if(rebase){offset=lastEnd>=0?lastEnd-t:0;rebase=false;}f.Timestamp=t+offset;lastEnd=std::max(lastEnd,f.Timestamp+duration);f.FrameRateN=mode.n;f.FrameRateD=mode.d;f.Flags=mode.interlaced?OMTVideoFlags_Interlaced:OMTVideoFlags_None;}
                f.ColorSpace=OMTColorSpace_BT709;f.DataLength=f.Stride*f.Height;p.video.assign((uint8_t*)data,(uint8_t*)data+f.DataLength);videoBytes+=f.DataLength;auto stamp=f.Timestamp;queue.push(std::move(p),true,stamp);
            }else if(video){queue.clearVideo();}
            if(audio){
                void* data=nullptr;__int64 t=0;int count=audio->GetSampleFrameCount();if(count<=0)return S_OK;if(count>48000)throw std::runtime_error("Invalid SDI audio packet");sdiCheck(audio->GetBytes(&data),"SDI audio bytes");sdiCheck(audio->GetPacketTime(&t,10000000),"SDI audio clock");if(!data)return S_OK;
                InputPacket p;auto& f=p.frame;f.Type=OMTFrameType_Audio;f.Codec=OMTCodec_FPA1;{std::lock_guard lock(stateMutex);if(rebase)return S_OK;f.Timestamp=t+offset;}
                int skip=std::max(0,count-5760);if(skip){queue.discardAudioSamples(skip);f.Timestamp+=int64_t(skip)*10000000/48000;count-=skip;}
                const int nc=audioChannels;f.SampleRate=48000;f.Channels=nc;f.SamplesPerChannel=count;p.audio.resize(size_t(count)*nc);auto samples=(int32_t*)data+skip*nc;
                for(int ch=0;ch<nc;++ch)for(int i=0;i<count;++i)p.audio[size_t(ch)*count+i]=float(samples[i*nc+ch]/2147483648.0);
                f.DataLength=int(p.audio.size()*4);audioBytes+=f.DataLength;auto stamp=f.Timestamp;queue.push(std::move(p),false,stamp,count);
            }
        }catch(const std::exception& e){fail(e.what());}catch(...){fail("Unknown SDI capture callback failure");}return S_OK;
    }
};
class SdiInput:public MediaInput {
    ComScope com;
    CComPtr<IDeckLink> device;
    CComPtr<IDeckLinkInput_v14_2_1> input;
    CComPtr<SdiCapture> capture;
    HANDLE lease=nullptr;
    std::optional<InputPacket> current;
    void stop(){if(input){input->StopStreams();input->SetCallback(nullptr);input->DisableAudioInput();input->DisableVideoInput();}if(capture)capture->queue.close();if(lease){ReleaseMutex(lease);CloseHandle(lease);lease=nullptr;}}
public:
    explicit SdiInput(int port){try{
        auto all=sdiDevices();if(port<1||port>int(all.size()))throw std::runtime_error("Invalid SDI port; use --list-sdi");device=all[port-1];if(!sdiCapable(device))throw std::runtime_error("SDI port is not an input in its current profile");
        auto key=sdiKey(device,port-1);lease=CreateMutexA(nullptr,FALSE,("Local\\SDIConverter2-Port-"+key).c_str());if(!lease)throw std::runtime_error("SDI port reservation failed");auto locked=WaitForSingleObject(lease,0);if(locked!=WAIT_OBJECT_0&&locked!=WAIT_ABANDONED){CloseHandle(lease);lease=nullptr;throw std::runtime_error("SDI port reserved by another channel");}
        __int64 busy=0;if(!sdiBusy(device,busy)||(busy&bmdDeviceCaptureBusy))throw std::runtime_error("SDI input is busy (another program captures it) or its busy status is unavailable");
        sdiCheck(device->QueryInterface(__uuidof(IDeckLinkInput_v14_2_1),(void**)&input),"SDI capture interface");CComPtr<IDeckLinkDisplayModeIterator> it;sdiCheck(input->GetDisplayModeIterator(&it),"SDI modes");SdiMode initial;bool found=false;
        for(;;){CComPtr<IDeckLinkDisplayMode> m;if(it->Next(&m)!=S_OK)break;try{auto value=sdiMode(m);if(!found){initial=value;found=true;}if(value.id==bmdModeHD1080i50){initial=value;break;}}catch(const std::exception&){}}
        if(!found)throw std::runtime_error("SDI card reports no supported HD mode");__int64 most=8;{CComPtr<IDeckLinkProfileAttributes> attributes;if(SUCCEEDED(device->QueryInterface(__uuidof(IDeckLinkProfileAttributes),(void**)&attributes)))attributes->GetInt(BMDDeckLinkMaximumAudioChannels,&most);}
        int channels=most>=16?16:8;{char forced[8]{};if(GetEnvironmentVariableA("FVS_SDI_CHANNELS",forced,sizeof forced)&&std::string(forced)=="8")channels=8;}capture.Attach(new SdiCapture(input,initial,channels));
        sdiCheck(input->EnableVideoInput(initial.id,bmdFormat8BitYUV,bmdVideoInputEnableFormatDetection),"Enable SDI video");sdiCheck(input->EnableAudioInput(bmdAudioSampleRate48kHz,bmdAudioSampleType32bitInteger,channels),"Enable SDI audio");sdiCheck(input->SetCallback(capture),"SDI callback");sdiCheck(input->StartStreams(),"Start SDI");std::cerr<<"SDI_INPUT port="<<port<<" name="<<sdiName(device)<<" key="<<key<<" audio_channels="<<channels<<"\n";
    }catch(...){stop();throw;}}
    ~SdiInput(){stop();}
    OMTMediaFrame* read(int ms)override{capture->check();current=capture->queue.waitFor(ms);capture->check();return current?current->bind():nullptr;}
    InputTraffic traffic()override{return {};}// SDI capture is not network ingress.
};
