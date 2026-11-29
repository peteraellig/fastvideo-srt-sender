// CPU path of the send side (Intel Quick Sync and software encoders): UYVY to the encoder's 4:2:0 format.
// Same size: SSE2, one core, about a millisecond for 1080p (swscale needed 8.4 ms on an i9-10900X).
// Other sizes: swscale spread over several cores.
#pragma once
#include <emmintrin.h>
#include <algorithm>
#include <cstdint>
#include <stdexcept>
extern "C" {
#include <libavutil/frame.h>
#include <libavutil/opt.h>
#include <libavutil/pixdesc.h>
#include <libswscale/swscale.h>
}

namespace cpuc {

// dst is NV12 or YUV420P with the size w x h of the source. woven: interlaced kept at full size, so each colour line
// is the average of two lines of the SAME field.
inline void uyvyTo420(const uint8_t* src,int srcStride,AVFrame* dst,bool woven){
    const int w=dst->width,h=dst->height;const bool nv12=dst->format==AV_PIX_FMT_NV12;
    const __m128i low=_mm_set1_epi16(0x00FF);
    for(int y=0;y<h;++y){
        const uint8_t* s=src+size_t(y)*srcStride;uint8_t* d=dst->data[0]+size_t(y)*dst->linesize[0];int x=0;
        for(;x+16<=w;x+=16){const __m128i a=_mm_loadu_si128((const __m128i*)(s+x*2)),b=_mm_loadu_si128((const __m128i*)(s+x*2+16));
            _mm_storeu_si128((__m128i*)(d+x),_mm_packus_epi16(_mm_srli_epi16(a,8),_mm_srli_epi16(b,8)));}
        for(;x<w;++x)d[x]=s[x*2+1];
    }
    for(int c=0;c<h/2;++c){
        const int top=woven?(c>>1)*4+(c&1):c*2,bottom=std::min(h-1,top+(woven?2:1));
        const uint8_t* s0=src+size_t(std::min(top,h-1))*srcStride;const uint8_t* s1=src+size_t(bottom)*srcStride;
        uint8_t* uv=nv12?dst->data[1]+size_t(c)*dst->linesize[1]:nullptr;
        uint8_t* u=nv12?nullptr:dst->data[1]+size_t(c)*dst->linesize[1];uint8_t* v=nv12?nullptr:dst->data[2]+size_t(c)*dst->linesize[2];
        int x=0; // x counts luma pixels: 16 of them carry 8 U/V pairs
        for(;x+16<=w;x+=16){
            const __m128i a=_mm_avg_epu8(_mm_loadu_si128((const __m128i*)(s0+x*2)),_mm_loadu_si128((const __m128i*)(s1+x*2)));
            const __m128i b=_mm_avg_epu8(_mm_loadu_si128((const __m128i*)(s0+x*2+16)),_mm_loadu_si128((const __m128i*)(s1+x*2+16)));
            const __m128i both=_mm_packus_epi16(_mm_and_si128(a,low),_mm_and_si128(b,low)); // U V U V ...
            if(nv12)_mm_storeu_si128((__m128i*)(uv+x),both);
            else{_mm_storel_epi64((__m128i*)(u+x/2),_mm_packus_epi16(_mm_and_si128(both,low),both));
                 _mm_storel_epi64((__m128i*)(v+x/2),_mm_packus_epi16(_mm_srli_epi16(both,8),both));}
        }
        for(;x+1<w;x+=2){const uint8_t cu=uint8_t((s0[x*2]+s1[x*2]+1)/2),cv=uint8_t((s0[x*2+2]+s1[x*2+2]+1)/2);
            if(nv12){uv[x]=cu;uv[x+1]=cv;}else{u[x/2]=cu;v[x/2]=cv;}}
    }
}

// Scaling UYVY with swscale on several threads.
class Scaler {
    SwsContext* sws=nullptr;AVFrame* in=nullptr;
    static void keep(void*,uint8_t*){} // the picture belongs to the capture packet
public:
    Scaler(int srcW,int srcH,int dstW,int dstH,AVPixelFormat dstFormat){
        sws=sws_alloc_context();in=av_frame_alloc();if(!sws||!in)throw std::runtime_error("scaler memory");
        av_opt_set_int(sws,"srcw",srcW,0);av_opt_set_int(sws,"srch",srcH,0);av_opt_set_int(sws,"src_format",AV_PIX_FMT_UYVY422,0);
        av_opt_set_int(sws,"dstw",dstW,0);av_opt_set_int(sws,"dsth",dstH,0);av_opt_set_int(sws,"dst_format",dstFormat,0);
        av_opt_set_int(sws,"sws_flags",SWS_BILINEAR,0);av_opt_set_int(sws,"threads",4,0);
        if(sws_init_context(sws,nullptr,nullptr)<0)throw std::runtime_error("scaler failed");
        auto cs=sws_getCoefficients(SWS_CS_ITU709);sws_setColorspaceDetails(sws,cs,0,cs,0,0,1<<16,1<<16);
        in->format=AV_PIX_FMT_UYVY422;in->width=srcW;in->height=srcH;
    }
    ~Scaler(){av_frame_free(&in);sws_freeContext(sws);}
    Scaler(const Scaler&)=delete;
    void scale(const uint8_t* src,int stride,AVFrame* dst){
        av_buffer_unref(&in->buf[0]);
        in->buf[0]=av_buffer_create(const_cast<uint8_t*>(src),size_t(stride)*in->height,&keep,nullptr,AV_BUFFER_FLAG_READONLY);
        if(!in->buf[0])throw std::runtime_error("scaler memory");
        in->data[0]=const_cast<uint8_t*>(src);in->linesize[0]=stride;
        const int r=sws_scale_frame(sws,dst,in);av_buffer_unref(&in->buf[0]);
        if(r<0)throw std::runtime_error("scaling failed");
    }
};
}
