cmake_minimum_required(VERSION 3.18)
project(sdncore_android LANGUAGES C CXX)

set(CMAKE_CXX_STANDARD 17)
set(CMAKE_CXX_STANDARD_REQUIRED ON)
set(CMAKE_CXX_EXTENSIONS OFF)

set(SDN_MOBILE_CORE_DIR "${CMAKE_CURRENT_SOURCE_DIR}/../../../../../core")

set(SDNCORE_BUILD_SHARED OFF CACHE BOOL "" FORCE)
set(SDNCORE_BUILD_E2E OFF CACHE BOOL "" FORCE)
add_subdirectory("${SDN_MOBILE_CORE_DIR}" "${CMAKE_CURRENT_BINARY_DIR}/sdncore_static")

add_library(sdncore_jni SHARED
  sdn_core_jni.cpp
)
set_target_properties(sdncore_jni PROPERTIES OUTPUT_NAME "sdncore")

target_include_directories(sdncore_jni PRIVATE
  "${SDN_MOBILE_CORE_DIR}/include"
)

target_compile_options(sdncore_jni PRIVATE
  -Wall -Wextra -Wno-unused-parameter
  -fvisibility=hidden -fvisibility-inlines-hidden
)

target_link_libraries(sdncore_jni PRIVATE sdncore)

# Enforce 16 KB ELF page alignment (Google Play Nov 2025+ Android 15+ mandate)
if(ANDROID OR (UNIX AND NOT APPLE))
  target_link_options(sdncore_jni PRIVATE
    "-Wl,-z,max-page-size=16384"
    "-Wl,-z,common-page-size=16384"
  )
endif()

if(ANDROID)
  find_library(log-lib log)
  target_link_libraries(sdncore_jni PRIVATE ${log-lib})
endif()
