// Parameter sets at every recovery point (intra refresh, 2026-12-03).
// With intra refresh the encoders write SPS/PPS (HEVC: VPS/SPS/PPS) only with the full key picture every 10 s. A receiver
// that joins in between (SRT caller starting, reconnect) cannot decode anything until then and waited up to 8 s. The
// encoder marks the start of every refresh cycle with a recovery point SEI; there the remembered parameter sets are put
// in front (after an access unit delimiter), so a decoder can start there and has a clean picture one second later.
// Intel H.264 writes that SEI only now and then: there the cycle starts are counted (the cycle begins at the key
// picture and lasts `cycle` pictures, no B pictures) and a recovery point SEI of our own is added.
#pragma once
#include <cstdint>
#include <cstring>
#include <vector>

namespace prep {

class Repeater {
    bool hevc=false;int cycle=0;int64_t sinceKey=-1;std::vector<uint8_t> sets;std::vector<uint8_t> ownSei; // the parameter sets of the last key picture, with start codes
    struct Nal{size_t start,head,end;int type;}; // start = first byte of the start code, head = NAL header
    std::vector<Nal> split(const uint8_t* d,size_t n)const{
        std::vector<Nal> out;size_t i=0;
        auto next=[&](size_t from,size_t& sc)->size_t{for(size_t k=from;k+2<n;++k)if(d[k]==0&&d[k+1]==0&&d[k+2]==1){sc=(k>0&&d[k-1]==0)?k-1:k;return k+3;}sc=n;return n;};
        size_t sc=0;size_t head=next(0,sc);
        while(head<n){size_t sc2=0;size_t h2=next(head,sc2);
            const int type=hevc?(d[head]>>1)&0x3F:d[head]&0x1F;out.push_back({sc,head,sc2,type});sc=sc2;head=h2;}
        return out;
    }
    bool isSet(int t)const{return hevc?(t>=32&&t<=34):(t==7||t==8);}
    bool isAud(int t)const{return hevc?t==35:t==9;}
    // SEI NAL with a recovery point message (payload type 6) among its messages
    bool recoverySei(const uint8_t* d,const Nal& x)const{
        if(hevc?x.type!=39:x.type!=6)return false;
        size_t p=x.head+(hevc?2:1);
        while(p<x.end){
            int type=0;while(p<x.end&&d[p]==0xFF){type+=255;++p;}if(p>=x.end)return false;type+=d[p++];
            int size=0;while(p<x.end&&d[p]==0xFF){size+=255;++p;}if(p>=x.end)return false;size+=d[p++];
            if(type==6)return true;
            p+=size_t(size);if(p<x.end&&d[p]==0x80)return false; // trailing bits
        }
        return false;
    }
public:
    // cycle: pictures per refresh cycle (frame rate x 1 s)
    Repeater(bool isHevc,int cyclePictures):hevc(isHevc),cycle(cyclePictures){
        if(!hevc&&cycle>1){ // H.264 SEI: recovery point, recovery_frame_cnt = cycle-1, exact match, no broken link
            std::vector<int> bits;auto ue=[&](unsigned v){++v;int n=0;while((v>>n)>1)++n;for(int i=0;i<n;++i)bits.push_back(0);for(int i=n;i>=0;--i)bits.push_back((v>>i)&1);};
            ue(unsigned(cycle-1));bits.push_back(1);bits.push_back(0);bits.push_back(0);bits.push_back(0);
            std::vector<uint8_t> payload;bits.push_back(1);while(bits.size()%8)bits.push_back(0); // payload ends with the alignment bits
            for(size_t i=0;i<bits.size();i+=8){int b=0;for(int k=0;k<8;++k)b=(b<<1)|bits[i+k];payload.push_back(uint8_t(b));}
            ownSei={0,0,0,1,0x06,0x06,uint8_t(payload.size())};ownSei.insert(ownSei.end(),payload.begin(),payload.end());ownSei.push_back(0x80);
        }
    }
    uint64_t inserted=0;
    // Returns true and fills out when the packet needs the parameter sets in front.
    bool apply(const uint8_t* d,size_t n,std::vector<uint8_t>& out){
        const auto nals=split(d,n);bool hasSets=false,recovery=false;size_t after=0; // insert position: after an AUD
        for(size_t k=0;k<nals.size();++k){const Nal& x=nals[k];
            if(isSet(x.type))hasSets=true;
            if(k==0&&isAud(x.type))after=x.end;
            if(recoverySei(d,x))recovery=true;}
        if(sinceKey>=0)++sinceKey;
        if(hasSets){sinceKey=0;sets.clear();for(const Nal& x:nals)if(isSet(x.type)){static const uint8_t sc[4]={0,0,0,1};sets.insert(sets.end(),sc,sc+4);sets.insert(sets.end(),d+x.head,d+x.end);}
            while(!sets.empty()&&sets.back()==0)sets.pop_back(); // trailing zero bytes belong to the next start code
            return false;}
        const bool cycleStart=!ownSei.empty()&&sinceKey>0&&cycle>0&&sinceKey%cycle==0;
        if((!recovery&&!cycleStart)||sets.empty())return false;
        out.clear();out.reserve(n+sets.size()+ownSei.size());out.insert(out.end(),d,d+after);out.insert(out.end(),sets.begin(),sets.end());
        if(!recovery)out.insert(out.end(),ownSei.begin(),ownSei.end());
        out.insert(out.end(),d+after,d+n);
        ++inserted;return true;
    }
};

}
