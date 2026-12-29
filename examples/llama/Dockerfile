# llama.cpp on the visitor's GPU, as Alpine packages it: nothing here is built or changed for
# snowglobe. Its Vulkan backend finds the GPU through Vulkan's own loader, as on any computer:
# with snowglobe.gpu="on" the build puts armless's Vulkan driver into the guest, which has the
# page's WebGPU do the work (or natively, the host's GPU).
FROM alpine:3.24.4

# vulkan-tools is vulkaninfo, which lists the GPUs that programs here can see
RUN apk add --no-cache llama.cpp llama.cpp-vulkan vulkan-tools

# SmolLM2 135M Instruct (Apache 2.0), in 4 bits: small, so it is soon in the tab
ARG MODEL=https://huggingface.co/bartowski/SmolLM2-135M-Instruct-GGUF/resolve/09816acd5d99df7be770d85ea30822623dab342c/SmolLM2-135M-Instruct-Q4_K_M.gguf
ARG MODEL_SHA256=2e8040ceae7815abe0dcb3540b9995eaa1fa0d2ca9e797d0a635ae4433c68c2d
ADD --checksum=sha256:${MODEL_SHA256} --chmod=644 ${MODEL} /models/smollm2.gguf

# One thread (llama.cpp's others would only wait for the GPU), and a context that suits the model
ENV LLAMA_ARG_MODEL=/models/smollm2.gguf LLAMA_ARG_THREADS=1 LLAMA_ARG_CTX_SIZE=2048 \
    LANG=C.UTF-8 TERM=xterm-256color HOME=/root
COPY motd /etc/motd
WORKDIR /root
CMD ["/bin/sh", "-c", "cat /etc/motd; PS1='$ ' exec /bin/sh -i"]

LABEL snowglobe.title="llama.cpp on your GPU" \
      snowglobe.ready="\$ " \
      snowglobe.gpu="on" \
      snowglobe.memory="1024" \
      snowglobe.exercise='["vulkaninfo --summary 2>&1 | tail -n 3", "llama-cli -st --simple-io -n 8 -p Hi 2>&1 | tail -n 3"]'
