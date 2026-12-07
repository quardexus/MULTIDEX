// Test-only exporter: use the production WGSL preprocessor and FP32 transform.
// No shader implementation is copied into this fixture.
#include "pre_wgsl.hpp"
#include "ggml-webgpu-fp32-compat.hpp"
#include <iostream>

int main(int argc, char ** argv) {
    if (argc < 3) {
        std::cerr << "usage: exporter shader-directory shader-file [macro ...]\n";
        return 2;
    }
    try {
        pre_wgsl::Options options;
        options.include_path = argv[1];
        for (int i = 3; i < argc; ++i) options.macros.emplace_back(argv[i]);
        pre_wgsl::Preprocessor preprocessor(options);
        std::cout << ggml_webgpu_shader_f32_compat(
            preprocessor.preprocess_file(std::string(argv[1]) + "/" + argv[2]));
        return 0;
    } catch (const std::exception & error) {
        std::cerr << error.what() << '\n';
        return 1;
    }
}
