# llama.cpp on your GPU

llama.cpp as Alpine packages it, in the browser tab, its model on the visitor's GPU. It uses the
GPU through Vulkan, as on any computer: nothing in the image was built or changed for snowglobe.

```
$ vulkaninfo --summary
$ llama-cli -st -p "Why is the sky blue?"
```

- **The image** is three Alpine packages, `llama.cpp`, `llama.cpp-vulkan` and `vulkan-tools`
  (`vulkaninfo`), and a model: SmolLM2 135M Instruct in 4 bits (Apache 2.0, 105 MB).
- **The driver** comes from the build: with `snowglobe.gpu="on"` it puts armless's Vulkan driver
  into the guest, where Vulkan's loader finds it. The driver sends the work to `gpu.internal:7070`,
  which the page answers with WebGPU (natively, the host's GPU does the work).
- **Without a GPU** (a browser without WebGPU) llama.cpp runs the model on the emulated CPU, which
  is much slower. `llama-cli -dev none` does so on purpose.

```sh
snowglobe build examples/llama --kernel none
snowglobe serve dist
```

`examples/ollama` reaches the same GPU another way: through WebGPU, with a backend compiled for it.
