#include "block_reader.hpp"

#include <algorithm>
#include <cstdint>
#include <fstream>
#include <iostream>
#include <memory>
#include <stdexcept>
#include <vector>

int main(int argc, char **argv) {
    if (argc != 3) {
        std::cerr << "Usage: vhsfs-image-dump <video> <output-squashfs>\n";
        return 2;
    }

    try {
        vhsfs::VideoCursorPool source(argv[1], 2);
        vhsfs::VirtualBlockReader::Options options;
        auto reader = vhsfs::VirtualBlockReader::create(source, options);
        std::ofstream output(argv[2], std::ios::binary | std::ios::trunc);
        if (!output)
            throw std::runtime_error("cannot open output image");

        constexpr size_t chunk_size = 4u << 20;
        std::vector<std::uint8_t> buffer(chunk_size);
        const std::uint64_t image_size = reader->image_size();
        for (std::uint64_t offset = 0; offset < image_size;) {
            const size_t count = static_cast<size_t>(
                std::min<std::uint64_t>(chunk_size, image_size - offset));
            const long read = reader->read_bytes(offset, buffer.data(), count);
            if (read != static_cast<long>(count))
                throw std::runtime_error("failed to decode SquashFS image bytes");
            output.write(reinterpret_cast<const char *>(buffer.data()),
                         static_cast<std::streamsize>(count));
            if (!output)
                throw std::runtime_error("failed to write SquashFS image");
            offset += count;
        }
        output.close();
        if (!output)
            throw std::runtime_error("failed to close SquashFS image");
    } catch (const std::exception &error) {
        std::cerr << "vhsfs-image-dump: " << error.what() << '\n';
        return 1;
    }
    return 0;
}
