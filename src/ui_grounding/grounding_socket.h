#pragma once

#include <stdint.h>
#include <math.h>

// Private, local-only protocol between the two native processes. A connection
// carries one JPEG (J) or resized RGB (R) and one fixed-size reply. R must
// first be acknowledged by the helper, before any pixels are sent.
// No files, user-selected endpoints or long-lived connections survive restart.
#define GROUNDING_SOCKET_NAME "aico.ui-grounding.v1"
#define GROUNDING_BOX_LIMIT 50
#define GROUNDING_MODEL_SIDE 960

typedef struct {
    int w, h;
    double scale;
} Letterbox;

// Both the RGA producer and the model's inverse transform must round the
// scaled content identically, including odd dimensions and half-pixel padding.
static inline Letterbox grounding_letterbox(int sw, int sh, int mw, int mh) {
    Letterbox b;
    b.scale = fmin((double)mw / sw, (double)mh / sh);
    b.w = (int)nearbyint(sw * b.scale);
    b.h = (int)nearbyint(sh * b.scale);
    return b;
}

typedef struct {
    uint16_t left, top, right, bottom;
} GroundingBox;

typedef struct {
    uint32_t count;
    uint32_t inference_us;
    GroundingBox boxes[GROUNDING_BOX_LIMIT];
} GroundingDetections;

#ifdef __linux__
#include <stddef.h>
#include <string.h>
#include <sys/socket.h>
#include <sys/un.h>
#include <unistd.h>

// Abstract sockets have no filesystem permissions. Authenticate both ends
// before transmitting any image, including if another uid bound the name.
static inline int grounding_same_user(int fd) {
    struct ucred peer;
    socklen_t size = sizeof peer;
    return getsockopt(fd, SOL_SOCKET, SO_PEERCRED, &peer, &size) == 0 &&
           size == sizeof peer && peer.uid == geteuid();
}

static inline socklen_t grounding_address(struct sockaddr_un *addr) {
    addr->sun_family = AF_UNIX;
    memcpy(addr->sun_path, "\0" GROUNDING_SOCKET_NAME, sizeof(GROUNDING_SOCKET_NAME));
    return offsetof(struct sockaddr_un, sun_path) + sizeof(GROUNDING_SOCKET_NAME);
}
#endif
