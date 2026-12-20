cmake_minimum_required(VERSION 3.16)
project(vhsfs_image_dump LANGUAGES C CXX)

set(CMAKE_CXX_STANDARD 20)
set(CMAKE_CXX_STANDARD_REQUIRED ON)

if(NOT VHSFS_SOURCE_DIR)
  message(FATAL_ERROR "VHSFS_SOURCE_DIR must point to a VHSFS checkout")
endif()

add_subdirectory("${VHSFS_SOURCE_DIR}" "${CMAKE_BINARY_DIR}/vhsfs")

add_executable(vhsfs-image-dump main.cpp)
target_include_directories(vhsfs-image-dump PRIVATE
  "${VHSFS_SOURCE_DIR}/src/decoder")
target_link_libraries(vhsfs-image-dump PRIVATE vhsfs_decoder)
set_target_properties(vhsfs-image-dump PROPERTIES
  RUNTIME_OUTPUT_DIRECTORY "${CMAKE_BINARY_DIR}")
set_target_properties(vhsfs-encode PROPERTIES
  RUNTIME_OUTPUT_DIRECTORY "${CMAKE_BINARY_DIR}")
