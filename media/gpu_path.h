// GPU path of the send side (NVENC): the UYVY picture is uploaded once per input, a compute shader turns it into
// NV12 in the size of each tile, and NVENC reads that texture. Nothing is converted or scaled on the CPU.
// Measured on i9-10900X + Quadro RTX 4000, 1080p50: 14.0 ms (swscale + NVENC) -> 6.6 ms (p4) / 4.9 ms (p1).
#pragma once
#include <d3d11.h>
#include <d3dcompiler.h>
#include <dxgi.h>
#include <wrl/client.h>
#include <memory>
#include <mutex>
#include <stdexcept>
#include <string>
#include <vector>
extern "C" {
#include <libavutil/hwcontext.h>
#include <libavutil/hwcontext_d3d11va.h>
}

namespace gpu {
using Microsoft::WRL::ComPtr;

inline void check(HRESULT r,const char* what){if(FAILED(r)){char b[128];std::snprintf(b,sizeof b,"%s failed (0x%08lx)",what,(unsigned long)r);throw std::runtime_error(b);}}

// UYVY is read as RGBA = U Y0 V Y1 at half width. rowStep 2 = first field only (interlaced input, smaller output).
// wovenFields 1 = interlaced kept at full size: chroma is averaged between lines of the same field.
// Scaling takes 2x2 filtered samples per output pixel, which covers reductions up to 3:1 without aliasing.
static const char* kShader = R"(
Texture2D<float4> src : register(t0);
RWTexture2D<float> dstY : register(u0);
RWTexture2D<float2> dstUV : register(u1);
cbuffer C : register(b0) { uint srcW, srcH, dstW, dstH, rowStep, wovenFields, pad0, pad1; };
float4 texel(int x, int y) { return src.Load(int3(clamp(x, 0, int(srcW/2)-1), clamp(y, 0, int(srcH)-1) * int(rowStep), 0)); }
float luma(int2 p) { p.x = clamp(p.x, 0, int(srcW)-1); float4 t = texel(p.x >> 1, p.y); return (p.x & 1) ? t.a : t.g; }
float lumaAt(float2 q) { q -= 0.5; int2 i = int2(floor(q)); float2 f = q - i;
  return lerp(lerp(luma(i), luma(i+int2(1,0)), f.x), lerp(luma(i+int2(0,1)), luma(i+int2(1,1)), f.x), f.y); }
float2 chromaAt(float2 q) { q -= 0.5; int2 i = int2(floor(q)); float2 f = q - i;
  return lerp(lerp(texel(i.x,i.y).rb, texel(i.x+1,i.y).rb, f.x), lerp(texel(i.x,i.y+1).rb, texel(i.x+1,i.y+1).rb, f.x), f.y); }
[numthreads(8,8,1)]
void lumaMain(uint3 id : SV_DispatchThreadID) {
  if (id.x >= dstW || id.y >= dstH) return;
  if (srcW == dstW && srcH == dstH) { dstY[id.xy] = luma(int2(id.xy)); return; }
  float2 s = float2(srcW, srcH) / float2(dstW, dstH); float sum = 0;
  [unroll] for (int j = 0; j < 2; j++) [unroll] for (int i = 0; i < 2; i++) sum += lumaAt((float2(id.xy) + (float2(i,j) + 0.5) / 2) * s);
  dstY[id.xy] = sum / 4;
}
[numthreads(8,8,1)]
void chromaMain(uint3 id : SV_DispatchThreadID) {
  if (id.x >= dstW/2 || id.y >= dstH/2) return;
  if (srcW == dstW && srcH == dstH) {
    int top = wovenFields ? int((id.y >> 1) * 4 + (id.y & 1)) : int(id.y * 2);
    int bottom = top + (wovenFields ? 2 : 1);
    dstUV[id.xy] = (texel(id.x, top).rb + texel(id.x, bottom).rb) / 2; return;
  }
  // chroma plane of the source: half width, full height (4:2:2)
  float2 s = float2(srcW/2, srcH) / float2(dstW/2, dstH/2); float2 sum = 0;
  [unroll] for (int j = 0; j < 2; j++) [unroll] for (int i = 0; i < 2; i++) sum += chromaAt((float2(id.xy) + (float2(i,j) + 0.5) / 2) * s);
  dstUV[id.xy] = sum / 4;
}
)";

// One uploaded input picture. Goes back to the pool when the last tile is done with it.
struct Picture {ComPtr<ID3D11Texture2D> texture;ComPtr<ID3D11ShaderResourceView> view;int width=0,height=0;};

class Device : public std::enable_shared_from_this<Device> {
public:
    AVBufferRef* ref=nullptr;ID3D11Device* device=nullptr;ID3D11DeviceContext* context=nullptr;AVD3D11VADeviceContext* hw=nullptr;
    ComPtr<ID3D11ComputeShader> lumaShader,chromaShader;
    // The immediate context is shared by all tile threads: every sequence of calls runs under this lock.
    struct Lock{AVD3D11VADeviceContext* h;explicit Lock(AVD3D11VADeviceContext* x):h(x){h->lock(h->lock_ctx);}~Lock(){h->unlock(h->lock_ctx);}};
    ~Device(){free.clear();lumaShader.Reset();chromaShader.Reset();av_buffer_unref(&ref);}

    // The one device of this process, on the NVIDIA adapter (on laptops the default adapter is the Intel one).
    static std::shared_ptr<Device> get(){
        static std::mutex m;static std::shared_ptr<Device> one;std::lock_guard l(m);
        if(!one){auto d=std::make_shared<Device>();d->open();one=d;}
        return one;
    }
    std::shared_ptr<Picture> upload(const uint8_t* uyvy,int stride,int width,int height){
        std::unique_ptr<Picture> p;
        {std::lock_guard l(poolMutex);while(!free.empty()&&!p){p=std::move(free.back());free.pop_back();if(p->width!=width||p->height!=height)p.reset();}}
        if(!p){
            p=std::make_unique<Picture>();p->width=width;p->height=height;
            D3D11_TEXTURE2D_DESC d{};d.Width=UINT(width/2);d.Height=UINT(height);d.MipLevels=1;d.ArraySize=1;d.Format=DXGI_FORMAT_R8G8B8A8_UNORM;d.SampleDesc.Count=1;
            d.Usage=D3D11_USAGE_DEFAULT;d.BindFlags=D3D11_BIND_SHADER_RESOURCE;
            check(device->CreateTexture2D(&d,nullptr,&p->texture),"input texture");check(device->CreateShaderResourceView(p->texture.Get(),nullptr,&p->view),"input view");
        }
        {Lock l(hw);context->UpdateSubresource(p->texture.Get(),0,nullptr,uyvy,UINT(stride),0);}
        auto self=shared_from_this();
        return std::shared_ptr<Picture>(p.release(),[self](Picture* x){std::lock_guard l(self->poolMutex);if(self->free.size()<8)self->free.emplace_back(x);else delete x;});
    }
private:
    std::mutex poolMutex;std::vector<std::unique_ptr<Picture>> free;
    void open(){
        std::string adapter;
        {ComPtr<IDXGIFactory1> factory;check(CreateDXGIFactory1(IID_PPV_ARGS(&factory)),"DXGI factory");
         for(UINT i=0;;++i){ComPtr<IDXGIAdapter1> a;if(factory->EnumAdapters1(i,&a)!=S_OK)break;DXGI_ADAPTER_DESC1 d{};a->GetDesc1(&d);if(d.VendorId==0x10DE){adapter=std::to_string(i);break;}}}
        if(adapter.empty())throw std::runtime_error("no NVIDIA adapter");
        if(av_hwdevice_ctx_create(&ref,AV_HWDEVICE_TYPE_D3D11VA,adapter.c_str(),nullptr,0)<0)throw std::runtime_error("no Direct3D 11 device");
        hw=(AVD3D11VADeviceContext*)((AVHWDeviceContext*)ref->data)->hwctx;device=hw->device;context=hw->device_context;
        for(int i=0;i<2;++i){
            ComPtr<ID3DBlob> code,errors;
            HRESULT r=D3DCompile(kShader,std::strlen(kShader),nullptr,nullptr,nullptr,i?"chromaMain":"lumaMain","cs_5_0",D3DCOMPILE_OPTIMIZATION_LEVEL3,0,&code,&errors);
            if(FAILED(r))throw std::runtime_error(std::string("shader: ")+(errors?(const char*)errors->GetBufferPointer():"?"));
            check(device->CreateComputeShader(code->GetBufferPointer(),code->GetBufferSize(),nullptr,i?&chromaShader:&lumaShader),"compute shader");
        }
    }
};

// Per tile: the frame pool NVENC reads from and the conversion into it.
class Scaler {
    std::shared_ptr<Device> dev;int w,h;
    ComPtr<ID3D11Texture2D> work;ComPtr<ID3D11UnorderedAccessView> uavY,uavUV;ComPtr<ID3D11Buffer> constants;
public:
    AVBufferRef* frames=nullptr;
    Scaler(std::shared_ptr<Device> d,int srcW,int srcH,bool firstFieldOnly,bool wovenFields,int dstW,int dstH):dev(std::move(d)),w(dstW),h(dstH){
        try{
            frames=av_hwframe_ctx_alloc(dev->ref);if(!frames)throw std::runtime_error("frame pool");
            auto fc=(AVHWFramesContext*)frames->data;fc->format=AV_PIX_FMT_D3D11;fc->sw_format=AV_PIX_FMT_NV12;fc->width=w;fc->height=h;
            fc->initial_pool_size=0; // single textures on demand (an NV12 texture array is refused by the driver)
            ((AVD3D11VAFramesContext*)fc->hwctx)->BindFlags=D3D11_BIND_RENDER_TARGET;
            if(av_hwframe_ctx_init(frames)<0)throw std::runtime_error("frame pool init");
            D3D11_TEXTURE2D_DESC t{};t.Width=UINT(w);t.Height=UINT(h);t.MipLevels=1;t.ArraySize=1;t.Format=DXGI_FORMAT_NV12;t.SampleDesc.Count=1;t.Usage=D3D11_USAGE_DEFAULT;t.BindFlags=D3D11_BIND_UNORDERED_ACCESS;
            check(dev->device->CreateTexture2D(&t,nullptr,&work),"work texture");
            D3D11_UNORDERED_ACCESS_VIEW_DESC u{};u.ViewDimension=D3D11_UAV_DIMENSION_TEXTURE2D;
            u.Format=DXGI_FORMAT_R8_UNORM;check(dev->device->CreateUnorderedAccessView(work.Get(),&u,&uavY),"luma view");
            u.Format=DXGI_FORMAT_R8G8_UNORM;check(dev->device->CreateUnorderedAccessView(work.Get(),&u,&uavUV),"chroma view");
            uint32_t values[8]={uint32_t(srcW),uint32_t(firstFieldOnly?srcH/2:srcH),uint32_t(w),uint32_t(h),firstFieldOnly?2u:1u,wovenFields?1u:0u,0,0};
            D3D11_BUFFER_DESC b{};b.ByteWidth=sizeof values;b.Usage=D3D11_USAGE_IMMUTABLE;b.BindFlags=D3D11_BIND_CONSTANT_BUFFER;D3D11_SUBRESOURCE_DATA init{values,0,0};
            check(dev->device->CreateBuffer(&b,&init,&constants),"constants");
        }catch(...){av_buffer_unref(&frames);throw;}
    }
    ~Scaler(){av_buffer_unref(&frames);}
    Scaler(const Scaler&)=delete;
    // Fills "out" (taken from the pool) with the picture. The GPU works on; NVENC waits for it by itself.
    void convert(const Picture& in,AVFrame* out){
        if(av_hwframe_get_buffer(frames,out,0)<0)throw std::runtime_error("no free GPU frame");
        Device::Lock lock(dev->hw);auto c=dev->context;
        ID3D11ShaderResourceView* srv=in.view.Get();ID3D11Buffer* cb=constants.Get();ID3D11UnorderedAccessView* views[2]={uavY.Get(),uavUV.Get()};
        c->CSSetShaderResources(0,1,&srv);c->CSSetConstantBuffers(0,1,&cb);c->CSSetUnorderedAccessViews(0,2,views,nullptr);
        c->CSSetShader(dev->lumaShader.Get(),nullptr,0);c->Dispatch(UINT((w+7)/8),UINT((h+7)/8),1);
        c->CSSetShader(dev->chromaShader.Get(),nullptr,0);c->Dispatch(UINT((w/2+7)/8),UINT((h/2+7)/8),1);
        ID3D11UnorderedAccessView* none[2]={};c->CSSetUnorderedAccessViews(0,2,none,nullptr);ID3D11ShaderResourceView* noSrv=nullptr;c->CSSetShaderResources(0,1,&noSrv);
        c->CopySubresourceRegion((ID3D11Texture2D*)out->data[0],UINT(intptr_t(out->data[1])),0,0,0,work.Get(),0,nullptr);
    }
};

// Attached to a captured picture so that the first tile uploads it and the others reuse it.
struct Slot {std::mutex m;std::shared_ptr<Picture> picture;};
}
