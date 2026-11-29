// Interlaced over SRT without field coding. NVENC on Turing cards (Quadro RTX 4000) refuses real interlaced coding,
// so the woven picture (both fields) is coded as one frame and only marked in the stream:
//   H.264: the standard way - pic_struct_present_flag in the SPS and a picture timing SEI "top field, then bottom".
//   H.264 and H.265: in addition a user data SEI of our own, which the FastVideo receiver reads in every case.
// HD SDI is always top field first.
#pragma once
#include <cstdint>
#include <cstring>
#include <vector>

namespace ilace {

static const uint8_t uuid[16]={0x46,0x61,0x73,0x74,0x56,0x69,0x64,0x65,0x6f,0x49,0x6e,0x74,0x6c,0x63,0x00,0x01}; // "FastVideoIntlc"

using Bytes=std::vector<uint8_t>;

inline Bytes unescape(const uint8_t* p,size_t n){Bytes o;o.reserve(n);int zeros=0;for(size_t i=0;i<n;++i){if(zeros>=2&&p[i]==3){zeros=0;continue;}o.push_back(p[i]);zeros=p[i]?0:zeros+1;}return o;}
inline void escapeInto(Bytes& out,const uint8_t* p,size_t n){int zeros=0;for(size_t i=0;i<n;++i){if(zeros>=2&&p[i]<=3){out.push_back(3);zeros=0;}out.push_back(p[i]);zeros=p[i]?0:zeros+1;}}

struct Reader {
    const Bytes& b;size_t pos=0;bool bad=false;
    explicit Reader(const Bytes& bytes):b(bytes){}
    uint32_t u(int n){uint32_t v=0;for(int i=0;i<n;++i){if(pos>=b.size()*8){bad=true;return 0;}v=(v<<1)|((b[pos>>3]>>(7-(pos&7)))&1);++pos;}return v;}
    uint32_t ue(){int z=0;while(!u(1)){if(bad||++z>31){bad=true;return 0;}}return (1u<<z)-1+u(z);}
    void se(){ue();}
};
struct Writer {
    Bytes b;int used=0;
    void u(uint32_t v,int n){for(int i=n-1;i>=0;--i){if(!used)b.push_back(0);b.back()|=uint8_t(((v>>i)&1)<<(7-used));used=(used+1)&7;}}
};

struct SpsInfo {bool known=false,delays=false,picStructAlready=false;int cpbBits=24,dpbBits=24;};

// Walks the H.264 SPS to pic_struct_present_flag and returns its bit position (-1: no VUI or not understood).
inline long findPicStruct(const Bytes& rbsp,SpsInfo& info){
    Reader r(rbsp);const uint32_t profile=r.u(8);r.u(16);r.ue();
    if(profile==100||profile==110||profile==122||profile==244||profile==44||profile==83||profile==86||profile==118||profile==128){
        const uint32_t chroma=r.ue();if(chroma==3)r.u(1);r.ue();r.ue();r.u(1);
        if(r.u(1))for(int i=0;i<(chroma!=3?8:12);++i)if(r.u(1)){int last=8,next=8;for(int j=0;j<(i<6?16:64)&&!r.bad;++j){if(next){const uint32_t k=r.ue();const int delta=(k&1)?int(k+1)/2:-int(k/2);next=(last+delta+256)%256;}last=next?next:last;}}
    }
    r.ue();const uint32_t poc=r.ue();if(poc==0)r.ue();else if(poc==1){r.u(1);r.se();r.se();const uint32_t n=r.ue();for(uint32_t i=0;i<n&&!r.bad;++i)r.se();}
    r.ue();r.u(1);r.ue();r.ue();if(!r.u(1))r.u(1);r.u(1);if(r.u(1)){r.ue();r.ue();r.ue();r.ue();}
    if(!r.u(1))return -1; // no VUI
    if(r.u(1)){if(r.u(8)==255)r.u(32);}
    if(r.u(1))r.u(1);
    if(r.u(1)){r.u(4);if(r.u(1))r.u(24);}
    if(r.u(1)){r.ue();r.ue();}
    if(r.u(1)){r.u(32);r.u(32);r.u(1);}
    auto hrd=[&]{const uint32_t count=r.ue();r.u(8);for(uint32_t i=0;i<=count&&!r.bad;++i){r.ue();r.ue();r.u(1);}r.u(5);info.cpbBits=int(r.u(5))+1;info.dpbBits=int(r.u(5))+1;r.u(5);};
    const bool nal=r.u(1)!=0;if(nal)hrd();const bool vcl=r.u(1)!=0;if(vcl)hrd();if(nal||vcl)r.u(1);
    info.delays=nal||vcl;
    const long at=long(r.pos);info.picStructAlready=r.u(1)!=0;
    return r.bad?-1:at;
}

inline void appendSei(Bytes& out,bool hevc,int type,const Bytes& payload){
    Bytes rbsp;rbsp.push_back(uint8_t(type));size_t n=payload.size();while(n>=255){rbsp.push_back(255);n-=255;}rbsp.push_back(uint8_t(n));
    rbsp.insert(rbsp.end(),payload.begin(),payload.end());rbsp.push_back(0x80);
    const uint8_t start[4]={0,0,0,1};out.insert(out.end(),start,start+4);
    if(hevc){out.push_back(0x4E);out.push_back(0x01);}else out.push_back(0x06);
    escapeInto(out,rbsp.data(),rbsp.size());
}
inline Bytes marker(){Bytes p(uuid,uuid+16);p.push_back('I');p.push_back('T');return p;}

// picture timing: the delays the encoder wrote (or zero), then pic_struct 3 = top field, bottom field.
inline Bytes picTiming(const SpsInfo& s,uint32_t cpb,uint32_t dpb){
    Writer w;if(s.delays){w.u(cpb,s.cpbBits);w.u(dpb,s.dpbBits);}
    w.u(3,4);w.u(0,1);w.u(0,1); // no clock time stamps for the two fields
    if(w.used){w.u(1,1);while(w.used)w.u(0,1);}
    return w.b;
}

class Marker {
    bool hevc;SpsInfo sps;
public:
    explicit Marker(bool isHevc):hevc(isHevc){}
    // One encoded picture in Annex B form -> the same picture, marked as interlaced.
    Bytes apply(const uint8_t* data,size_t size){
        struct Nal{size_t begin,end;};std::vector<Nal> nals;
        for(size_t i=0;i+3<=size;){
            if(data[i]==0&&data[i+1]==0&&data[i+2]==1){if(!nals.empty()){size_t e=i;while(e>nals.back().begin&&data[e-1]==0)--e;nals.back().end=e;}nals.push_back({i+3,size});i+=3;}else ++i;
        }
        Bytes out;out.reserve(size+96);bool inserted=false,haveTiming=false;uint32_t cpb=0,dpb=0;
        auto put=[&](const uint8_t* p,size_t n){const uint8_t start[4]={0,0,0,1};out.insert(out.end(),start,start+4);out.insert(out.end(),p,p+n);};
        for(const Nal& nal:nals){
            const uint8_t* p=data+nal.begin;const size_t n=nal.end-nal.begin;if(!n)continue;
            const int type=hevc?(p[0]>>1)&63:p[0]&31;
            if(!hevc&&type==7){ // SPS: switch pic_struct_present_flag on (one bit)
                Bytes rbsp=unescape(p+1,n-1);SpsInfo info;const long bit=findPicStruct(rbsp,info);
                if(bit>=0){info.known=true;sps=info;rbsp[size_t(bit)>>3]|=uint8_t(0x80>>(bit&7));Bytes fresh{p[0]};escapeInto(fresh,rbsp.data(),rbsp.size());put(fresh.data(),fresh.size());continue;}
                sps.known=false;
            }
            if(!hevc&&type==6&&sps.known){ // SEI of the encoder: its picture timing (says "frame") is taken out and written new
                const Bytes rbsp=unescape(p+1,n-1);size_t at=0;Bytes keep;bool changed=false;
                while(at+2<=rbsp.size()&&!(rbsp[at]==0x80&&at+1==rbsp.size())){
                    const size_t first=at;int kind=0;while(at<rbsp.size()&&rbsp[at]==255){kind+=255;++at;}if(at>=rbsp.size())break;kind+=rbsp[at++];
                    size_t len=0;while(at<rbsp.size()&&rbsp[at]==255){len+=255;++at;}if(at>=rbsp.size())break;len+=rbsp[at++];if(at+len>rbsp.size())break;
                    if(kind==1){changed=true;if(sps.picStructAlready||sps.delays){Bytes t(rbsp.begin()+at,rbsp.begin()+at+len);Reader r(t);if(sps.delays){cpb=r.u(sps.cpbBits);dpb=r.u(sps.dpbBits);haveTiming=!r.bad;}}}
                    else keep.insert(keep.end(),rbsp.begin()+first,rbsp.begin()+at+len);
                    at+=len;
                }
                if(changed){if(!keep.empty()){keep.push_back(0x80);Bytes fresh{p[0]};escapeInto(fresh,keep.data(),keep.size());put(fresh.data(),fresh.size());}continue;}
            }
            const bool slice=hevc?type<32:(type>=1&&type<=5);
            if(slice&&!inserted){inserted=true;appendSei(out,hevc,5,marker());if(!hevc&&sps.known)appendSei(out,false,1,picTiming(sps,haveTiming?cpb:0,haveTiming?dpb:0));}
            put(p,n);
        }
        return out;
    }
};
}
