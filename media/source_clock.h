// The clock of a source over days and weeks (Peter, 2026-12-26). Plain C++, the same for Windows and macOS.
//
// SourceClock puts the time stamps of a source on one steady time line, picture and sound together. A source may set
// its clock back (vMix did on 2026-12-01) or forward by hours. A step forward used to reach the muxer as it was: with a
// fixed transport rate it fills the time in between with null packets, 26 hours of them, and the stream stood still.
// Picture and sound jump one after the other, so for a moment packets of both clocks come mixed: the shift before the
// last jump stays valid beside the new one. If only one of the two jumps, both shifts stay in use.
//
// SoundFollower keeps the counted sound samples at the time stamps of the source. The two clocks differ by some
// millionths (20 ppm = 1.7 s per day), and a lost packet shifts the sound for good. One sample per AAC frame (21 ms)
// is moved in the time stamps until it fits again: not audible, and it follows up to 970 ppm.
#pragma once
#include <algorithm>
#include <cmath>
#include <cstdint>
#include <cstdlib>

namespace srcclock {

class SourceClock {
    static constexpr int64_t second=10000000; // time stamps count in 100 ns
    bool started=false;
    int64_t shift=0,before=0,last=0,heard=0;
    int64_t next[2]={INT64_MIN,INT64_MIN}; // where the next picture [0] or sound packet [1] belongs
public:
    int64_t jumped=0; // the step of the last call, 0 = none
    // t: time stamp of the packet, length: its duration, now: steady clock, all in 100 ns; kind 0 picture, 1 sound.
    // Returns what to add to t for the time on the stream's line.
    int64_t map(int kind,int64_t t,int64_t length,int64_t now){const int64_t s=find(kind,t,now);next[kind]=t+s+length;return s;}
private:
    int64_t find(int kind,int64_t t,int64_t now){
        jumped=0;
        const int64_t waited=started?now-heard:0;heard=now;
        if(!started){started=true;last=t;return 0;}
        for(int64_t s:{shift,before})if(std::llabs(t+s-last)<=second){last=std::max(last,t+s);return s;}
        const int64_t step=t+shift-last;
        // The source was really away for a few seconds: the time that passed stays in the stream, as always.
        if(step>0&&waited<=10*second&&std::llabs(step-waited)<=second){last=t+shift;return shift;}
        jumped=step;before=shift;
        // Without a gap: the packet follows the last one of its kind, so picture and sound keep their distance.
        const int64_t to=(next[kind]==INT64_MIN?last:next[kind])+(waited>second/2?second:0);
        shift=to-t;last=std::max(last,to);return shift;
    }
};

class SoundFollower {
    double off=0;bool moving=false;
public:
    bool moved=false; // it had to follow at least once
    void reset(){off=0;moving=false;}
    // samples: where the packet belongs minus where the counted sound stands; averaged over about 64 packets
    void packet(int64_t samples){off+=(double(samples)-off)/64;}
    // Called for every encoded frame: -1, 0 or +1 sample for its time stamp. Starts at 5 ms, ends at 0.5 ms.
    int step(){
        if(!moving&&std::fabs(off)>240)moving=moved=true;
        if(moving&&std::fabs(off)<24)moving=false;
        if(!moving)return 0;
        const int s=off>0?1:-1;off-=s;return s;
    }
};

}
