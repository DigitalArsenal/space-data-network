cmake_minimum_required(VERSION 3.18)
project(SDNCore LANGUAGES C CXX)

set(CMAKE_CXX_STANDARD 17)
set(CMAKE_CXX_STANDARD_REQUIRED ON)
set(CMAKE_CXX_EXTENSIONS OFF)

option(SDNCORE_BUILD_SHARED "Build shared library (libsdncore.so) instead of static archive" OFF)
option(SDNCORE_BUILD_E2E "Build native C++17 E2E verification binary" ON)

set(SDNCORE_GENERATED_DIR "${CMAKE_CURRENT_SOURCE_DIR}/build/generated" CACHE PATH "Generated SDS v1.363.0 C++ headers")
set(SDNCORE_FLATBUFFERS_INCLUDE "${CMAKE_CURRENT_SOURCE_DIR}/build/include" CACHE PATH "FlatBuffers C++ runtime include dir")

set(SDNCORE_SOURCES
  src/sdn_crypto.cpp
  src/sdn_dva.cpp
  src/sdn_epm_cache.cpp
  src/sdn_identity.cpp
  src/sdn_overflight.cpp
  src/sdn_opsec_gnss.cpp
  src/sdn_push.cpp
)

if(SDNCORE_BUILD_SHARED)
  add_library(sdncore SHARED ${SDNCORE_SOURCES})
else()
  add_library(sdncore STATIC ${SDNCORE_SOURCES})
endif()

target_include_directories(sdncore
  PUBLIC
    "${CMAKE_CURRENT_SOURCE_DIR}/include"
  PRIVATE
    "${SDNCORE_GENERATED_DIR}"
    "${SDNCORE_FLATBUFFERS_INCLUDE}"
)

if(MSVC)
  target_compile_options(sdncore PRIVATE /W3)
else()
  target_compile_options(sdncore PRIVATE
    -Wall -Wextra -Wno-unused-parameter
    -fvisibility=hidden -fvisibility-inlines-hidden
  )
endif()

# Enforce 16 KB ELF page alignment (Google Play Nov 2025+ Android 15+ mandate)
if(SDNCORE_BUILD_SHARED AND NOT APPLE AND NOT WIN32)
  target_link_options(sdncore PRIVATE
    "-Wl,-z,max-page-size=16384"
    "-Wl,-z,common-page-size=16384"
  )
endif()

if(SDNCORE_BUILD_E2E)
  add_executable(sdn_core_e2e tests/sdn_core_e2e.cpp)
  target_link_libraries(sdn_core_e2e PRIVATE sdncore)
  target_include_directories(sdn_core_e2e PRIVATE
    "${CMAKE_CURRENT_SOURCE_DIR}/include"
    "${SDNCORE_GENERATED_DIR}"
    "${SDNCORE_FLATBUFFERS_INCLUDE}"
  )
endif()
