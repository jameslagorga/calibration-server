# Stage 1: Build the calico C++ application. This stage is based on the original calico Dockerfile.
FROM ubuntu:22.04 as calico-builder
MAINTAINER Amy Tabb
ARG DEBIAN_FRONTEND=noninteractive
RUN apt-get update && apt-get install -y --no-install-recommends \
    build-essential \
    cmake \
    git \
    libgtk2.0-dev \
    pkg-config \
    libavcodec-dev \
    libavformat-dev \
    libswscale-dev \
    libtbb2 \
    libtbb-dev \
    libjpeg-dev \
    libpng-dev \
    libtiff-dev \
    libeigen3-dev \
    liblapack-dev \
    libatlas-base-dev \
    libgomp1 \
    libgoogle-glog-dev \
    libgflags-dev \
    libsuitesparse-dev \
    wget \
    unzip \
    g++ \
    libv4l-dev && \
    rm -rf /var/lib/apt/lists/*

# Install Google Cloud SDK
RUN apt-get update && apt-get install -y --no-install-recommends gnupg curl && \
    curl https://packages.cloud.google.com/apt/doc/apt-key.gpg | gpg --dearmor -o /usr/share/keyrings/cloud.google.gpg && \
    echo "deb [signed-by=/usr/share/keyrings/cloud.google.gpg] https://packages.cloud.google.com/apt cloud-sdk main" | tee -a /etc/apt/sources.list.d/google-cloud-sdk.list && \
    apt-get update && \
    apt-get install -y google-cloud-sdk && \
    rm -rf /var/lib/apt/lists/*

## opencv
WORKDIR /
RUN wget --no-check-certificate -O opencv.zip https://github.com/opencv/opencv/archive/4.3.0.zip && \
    wget --no-check-certificate -O opencv_contrib.zip https://github.com/opencv/opencv_contrib/archive/4.3.0.zip && \
    unzip opencv.zip && \
    unzip opencv_contrib.zip && \
    mkdir /opencv-build && \
    cd /opencv-build && \
    cmake -D CMAKE_BUILD_TYPE=Release -D OPENCV_EXTRA_MODULES_PATH=/opencv_contrib-4.3.0/modules CMAKE_INSTALL_PREFIX=/usr/local -DBUILD_LIST=core,imgproc,imgcodecs,aruco,calib3d,highgui,videoio /opencv-4.3.0 && \
    make -j8 && \
    make install

## ceres
WORKDIR /
RUN git config --global http.sslVerify false && git clone --recurse-submodules https://ceres-solver.googlesource.com/ceres-solver
WORKDIR /ceres-build/
RUN cmake /ceres-solver && make -j8 && make install

## apriltags-lib
WORKDIR /
RUN git config --global http.sslVerify false && git clone https://github.com/amy-tabb/apriltags-lib.git
WORKDIR /apriltags-lib/build
RUN cmake /apriltags-lib && make -j8 && make install

## apriltag
WORKDIR /
RUN git config --global http.sslVerify false && git clone https://github.com/AprilRobotics/apriltag.git
WORKDIR /apriltag/build/
RUN cmake -B build -DCMAKE_BUILD_TYPE=Release /apriltag && cmake --build build --target install /apriltag

## calico
WORKDIR /
# Copy calico source code from the build context (assuming context is calibration/server)
COPY calibration/calico/src /calico/src
WORKDIR /calico/build/
RUN cmake /calico/src && make -j8

# Ensure all dynamic libraries are found
RUN ldconfig

# ---

# Stage 2: Build the Go server
FROM golang:1.24 as server-builder
WORKDIR /app
COPY calibration/server/go.mod calibration/server/go.sum ./
RUN go mod download
# Copy only main.go, assuming it's the only source file for the server
COPY calibration/server/main.go ./
RUN CGO_ENABLED=0 GOOS=linux go build -o calibration-server .

# ---

# Stage 3: Final image combining both
# Use the calico-builder as the base, as it has all the runtime dependencies for the C++ app
FROM calico-builder as final
WORKDIR /app

# Copy the Go server binary from the server-builder stage
COPY --from=server-builder /app/calibration-server /usr/local/bin/

# The calico binary is already at /calico/build/calico from the base stage.
# We also have the detector_params.yml at /calico/src/detector_params.yml

# Set the entrypoint to the calibration server
CMD ["/usr/local/bin/calibration-server"]