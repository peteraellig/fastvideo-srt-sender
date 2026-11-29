#pragma once
#include <cstdint>
#include <stdexcept>

struct VideoFormat {
    int width,height,n,d;
    bool interlaced;
    int outputN()const{return n*(interlaced?2:1);}
    int outputs()const{return interlaced?2:1;}
    int64_t fieldTicks(int field)const{return int64_t(field)*90000*d/outputN();}
    void validate()const{
        if(n<=0||d<=0||n>120000||d>10000)throw std::runtime_error("Invalid source frame rate");
        if((width!=1920||height!=1080)&&(width!=1280||height!=720))throw std::runtime_error("Supported inputs: 1920x1080 or 1280x720");
        if(interlaced&&height!=1080)throw std::runtime_error("Interlaced input must be 1080i");
        bool rate=false;
        for(int r:{25,30,50,60})if(int64_t(outputN())==int64_t(r)*d)rate=true;
        if(int64_t(outputN())*1001==int64_t(30000)*d||int64_t(outputN())*1001==int64_t(60000)*d)rate=true;
        if(!rate||(interlaced&&outputN()<int64_t(50)*d))throw std::runtime_error("Unsupported rate: expected 50, 60000/1001 or 60 (progressive also 25/29.97/30)");
    }
};
