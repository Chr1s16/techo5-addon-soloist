/* Standalone libpulse.so.0 shim for running Spotify Soloist on TECHO5 without PulseAudio.
 *
 * - Implements the PulseAudio client symbols used by Soloist (threaded mainloop, context, playback
 *   stream, volume, timing info) directly in-process.
 * - Streams framed PCM + control events over a local Unix socket (SOLOIST_AUDIO_SOCK) to the
 *   techo5-soloist Go daemon, which resamples to 48 kHz S16_LE stereo and feeds TECHO5's audio.sock.
 * - Interposes bind() to pin Soloist's ephemeral ZeroConf TCP listener to SOLOIST_ZC_PORT (7870)
 *   so TECHO5's add-on firewall rule opens it cleanly.
 *
 * MIT License. Copyright (c) 2026 Chr1s16. */
#define _GNU_SOURCE
#include "pa_abi.h"

#include <arpa/inet.h>
#include <dlfcn.h>
#include <errno.h>
#include <fcntl.h>
#include <netinet/in.h>
#include <poll.h>
#include <pthread.h>
#include <signal.h>
#include <stdio.h>
#include <stdlib.h>
#include <string.h>
#include <sys/ioctl.h>
#include <sys/socket.h>
#include <sys/un.h>
#include <time.h>
#include <unistd.h>

/* ------------------------------------------------------------------ helpers */

static int debug_on(void)
{
    static int cached = -1;
    if (cached < 0) {
        const char *e = getenv("SOLOSHIM_DEBUG");
        cached = (e && *e && strcmp(e, "0") != 0) ? 1 : 0;
    }
    return cached;
}

static uint64_t mono_ns(void)
{
    struct timespec ts;
    clock_gettime(CLOCK_MONOTONIC, &ts);
    return (uint64_t)ts.tv_sec * 1000000000ULL + (uint64_t)ts.tv_nsec;
}

static size_t sample_size(pa_sample_format_t f)
{
    switch (f) {
    case PA_SAMPLE_U8:
    case PA_SAMPLE_ALAW:
    case PA_SAMPLE_ULAW:
        return 1;
    case PA_SAMPLE_S16LE:
    case PA_SAMPLE_S16BE:
        return 2;
    case PA_SAMPLE_S24LE:
    case PA_SAMPLE_S24BE:
        return 3;
    case PA_SAMPLE_FLOAT32LE:
    case PA_SAMPLE_FLOAT32BE:
    case PA_SAMPLE_S32LE:
    case PA_SAMPLE_S32BE:
    case PA_SAMPLE_S24_32LE:
    case PA_SAMPLE_S24_32BE:
        return 4;
    default:
        return 2;
    }
}

static size_t frame_size(const pa_sample_spec *ss)
{
    if (!ss || ss->channels == 0) return 4;
    return sample_size(ss->format) * ss->channels;
}

static size_t bytes_per_sec(const pa_sample_spec *ss)
{
    if (!ss || ss->rate == 0) return 44100 * 4;
    return (size_t)ss->rate * frame_size(ss);
}

/* ------------------------------------------------------------------ bind() interposer for ZeroConf port */

typedef int (*bind_fn)(int, const struct sockaddr *, socklen_t);
static pthread_mutex_t zc_mu = PTHREAD_MUTEX_INITIALIZER;
static int zc_bound4 = 0, zc_bound6 = 0;

int bind(int fd, const struct sockaddr *addr, socklen_t addrlen)
{
    static bind_fn real_bind = NULL;
    if (!real_bind) real_bind = (bind_fn)dlsym(RTLD_NEXT, "bind");
    if (!real_bind) { errno = ENOSYS; return -1; }

    const char *pstr = getenv("SOLOIST_ZC_PORT");
    int type = 0;
    socklen_t tl = sizeof(type);
    if (pstr && *pstr && addr && getsockopt(fd, SOL_SOCKET, SO_TYPE, &type, &tl) == 0 && type == SOCK_STREAM) {
        int port = atoi(pstr);
        if (port >= 1024 && port <= 65535) {
            if (addr->sa_family == AF_INET && addrlen >= (socklen_t)sizeof(struct sockaddr_in)) {
                struct sockaddr_in in;
                memcpy(&in, addr, sizeof(in));
                uint32_t ip = ntohl(in.sin_addr.s_addr);
                if (in.sin_port == 0 && (ip == INADDR_ANY || (ip >> 24) != 127)) {
                    pthread_mutex_lock(&zc_mu);
                    int take = !zc_bound4;
                    if (take) zc_bound4 = 1;
                    pthread_mutex_unlock(&zc_mu);
                    if (take) {
                        int one = 1;
                        setsockopt(fd, SOL_SOCKET, SO_REUSEADDR, &one, sizeof(one));
                        in.sin_port = htons((uint16_t)port);
                        int r = real_bind(fd, (const struct sockaddr *)&in, sizeof(in));
                        if (r == 0) {
                            if (debug_on()) fprintf(stderr, "soloshim: pinned IPv4 ZeroConf TCP port to %d\n", port);
                            return 0;
                        }
                        pthread_mutex_lock(&zc_mu);
                        zc_bound4 = 0;
                        pthread_mutex_unlock(&zc_mu);
                    }
                }
            } else if (addr->sa_family == AF_INET6 && addrlen >= (socklen_t)sizeof(struct sockaddr_in6)) {
                struct sockaddr_in6 in6;
                memcpy(&in6, addr, sizeof(in6));
                if (in6.sin6_port == 0 && !IN6_IS_ADDR_LOOPBACK(&in6.sin6_addr)) {
                    pthread_mutex_lock(&zc_mu);
                    int take = !zc_bound6;
                    if (take) zc_bound6 = 1;
                    pthread_mutex_unlock(&zc_mu);
                    if (take) {
                        int one = 1;
                        setsockopt(fd, SOL_SOCKET, SO_REUSEADDR, &one, sizeof(one));
                        in6.sin6_port = htons((uint16_t)port);
                        int r = real_bind(fd, (const struct sockaddr *)&in6, sizeof(in6));
                        if (r == 0) {
                            if (debug_on()) fprintf(stderr, "soloshim: pinned IPv6 ZeroConf TCP port to %d\n", port);
                            return 0;
                        }
                        pthread_mutex_lock(&zc_mu);
                        zc_bound6 = 0;
                        pthread_mutex_unlock(&zc_mu);
                    }
                }
            }
        }
    }
    return real_bind(fd, addr, addrlen);
}

/* ------------------------------------------------------------------ framed Unix socket to Go bridge */

static pthread_mutex_t sock_mu = PTHREAD_MUTEX_INITIALIZER;
static int bridge_fd = -1;
static uint64_t last_dial_ns = 0;

static void bridge_close_locked(void)
{
    if (bridge_fd >= 0) {
        close(bridge_fd);
        bridge_fd = -1;
    }
}

static int bridge_ensure_locked(void)
{
    if (bridge_fd >= 0) return 0;
    const char *path = getenv("SOLOIST_AUDIO_SOCK");
    if (!path || !*path) return -1;

    uint64_t now = mono_ns();
    if (last_dial_ns && (now - last_dial_ns) < 200000000ULL) return -1;
    last_dial_ns = now;

    int fd = socket(AF_UNIX, SOCK_STREAM | SOCK_CLOEXEC, 0);
    if (fd < 0) return -1;

    int sndbuf = 32768;
    setsockopt(fd, SOL_SOCKET, SO_SNDBUF, &sndbuf, sizeof(sndbuf));

    struct sockaddr_un un;
    memset(&un, 0, sizeof(un));
    un.sun_family = AF_UNIX;
    if (strlen(path) >= sizeof(un.sun_path)) {
        close(fd);
        return -1;
    }
    strcpy(un.sun_path, path);

    if (connect(fd, (struct sockaddr *)&un, sizeof(un)) < 0) {
        close(fd);
        return -1;
    }
    bridge_fd = fd;
    if (debug_on()) fprintf(stderr, "soloshim: connected audio bridge %s\n", path);
    return 0;
}

static int send_all_locked(const void *buf, size_t len)
{
    const uint8_t *p = (const uint8_t *)buf;
    while (len > 0) {
        ssize_t n = send(bridge_fd, p, len, MSG_NOSIGNAL);
        if (n < 0) {
            if (errno == EINTR) continue;
            bridge_close_locked();
            return -1;
        }
        if (n == 0) {
            bridge_close_locked();
            return -1;
        }
        p += (size_t)n;
        len -= (size_t)n;
    }
    return 0;
}

static int bridge_send(uint8_t type, const void *payload, uint32_t len)
{
    uint8_t hdr[8];
    hdr[0] = type;
    hdr[1] = 0;
    hdr[2] = 0;
    hdr[3] = 0;
    hdr[4] = (uint8_t)(len & 0xff);
    hdr[5] = (uint8_t)((len >> 8) & 0xff);
    hdr[6] = (uint8_t)((len >> 16) & 0xff);
    hdr[7] = (uint8_t)((len >> 24) & 0xff);

    pthread_mutex_lock(&sock_mu);
    int rc = bridge_ensure_locked();
    if (rc == 0) {
        rc = send_all_locked(hdr, sizeof(hdr));
        if (rc == 0 && len > 0) rc = send_all_locked(payload, len);
    }
    pthread_mutex_unlock(&sock_mu);
    return rc;
}

/* Returns 1 if bridge socket can accept writes without blocking, 0 if backed up. */
static int bridge_can_write(void)
{
    pthread_mutex_lock(&sock_mu);
    int fd = bridge_fd;
    pthread_mutex_unlock(&sock_mu);
    if (fd < 0) return 1; /* allow token-bucket pacing when disconnected */

    struct pollfd pfd;
    pfd.fd = fd;
    pfd.events = POLLOUT;
    pfd.revents = 0;
    int r = poll(&pfd, 1, 0);
    if (r < 0) return 1;
    if (r == 0) return 0;
    if (pfd.revents & (POLLERR | POLLHUP | POLLNVAL)) return 1;
    return (pfd.revents & POLLOUT) ? 1 : 0;
}

/* ------------------------------------------------------------------ PulseAudio objects */

struct pa_mainloop_api {
    void *userdata;
};

struct pa_threaded_mainloop {
    pthread_mutex_t mu;
    pthread_cond_t cond;
    pa_mainloop_api api;
    int running;
};

struct pa_operation {
    int ref;
    pa_operation_state_t state;
};

struct pa_proplist {
    int dummy;
};

struct pa_context {
    int ref;
    pa_threaded_mainloop *ml;
    pa_context_state_t state;
    pa_context_notify_cb_t state_cb;
    void *state_ud;
    pa_context_subscribe_cb_t sub_cb;
    void *sub_ud;
    pa_stream *active_stream;
    pa_cvolume vol;
    int muted;
};

struct pa_stream {
    int ref;
    pa_context *ctx;
    uint32_t index;
    pa_stream_state_t state;
    pa_sample_spec ss;
    pa_channel_map cm;
    pa_buffer_attr attr;
    int corked;
    int started;
    pa_stream_notify_cb_t state_cb;
    void *state_ud;
    pa_stream_notify_cb_t started_cb;
    void *started_ud;
    pa_stream_notify_cb_t underflow_cb;
    void *underflow_ud;
    pa_stream_request_cb_t write_cb;
    void *write_ud;

    /* Pacing & timing */
    int64_t write_index;
    int64_t read_index;
    int64_t since_underrun;
    uint64_t last_pace_ns;
    double credit_bytes;
    pa_timing_info timing;
};

static pa_operation *op_done(void)
{
    pa_operation *op = (pa_operation *)calloc(1, sizeof(*op));
    if (!op) return NULL;
    op->ref = 1;
    op->state = PA_OPERATION_DONE;
    return op;
}

/* ------------------------------------------------------------------ threaded mainloop */

pa_threaded_mainloop *pa_threaded_mainloop_new(void)
{
    pa_threaded_mainloop *m = (pa_threaded_mainloop *)calloc(1, sizeof(*m));
    if (!m) return NULL;
    pthread_mutexattr_t a;
    pthread_mutexattr_init(&a);
    pthread_mutexattr_settype(&a, PTHREAD_MUTEX_RECURSIVE);
    pthread_mutex_init(&m->mu, &a);
    pthread_mutexattr_destroy(&a);
    pthread_cond_init(&m->cond, NULL);
    m->api.userdata = m;
    return m;
}

void pa_threaded_mainloop_free(pa_threaded_mainloop *m)
{
    if (!m) return;
    pthread_cond_destroy(&m->cond);
    pthread_mutex_destroy(&m->mu);
    free(m);
}

int pa_threaded_mainloop_start(pa_threaded_mainloop *m)
{
    if (!m) return -1;
    m->running = 1;
    return 0;
}

void pa_threaded_mainloop_stop(pa_threaded_mainloop *m)
{
    if (!m) return;
    m->running = 0;
}

void pa_threaded_mainloop_lock(pa_threaded_mainloop *m)
{
    if (m) pthread_mutex_lock(&m->mu);
}

void pa_threaded_mainloop_unlock(pa_threaded_mainloop *m)
{
    if (m) pthread_mutex_unlock(&m->mu);
}

void pa_threaded_mainloop_wait(pa_threaded_mainloop *m)
{
    if (!m) return;
    struct timespec ts;
    clock_gettime(CLOCK_REALTIME, &ts);
    ts.tv_nsec += 50000000L; /* 50 ms safety bound so no wait ever deadlocks */
    if (ts.tv_nsec >= 1000000000L) {
        ts.tv_sec += 1;
        ts.tv_nsec -= 1000000000L;
    }
    pthread_cond_timedwait(&m->cond, &m->mu, &ts);
}

void pa_threaded_mainloop_signal(pa_threaded_mainloop *m, int wait_for_accept)
{
    (void)wait_for_accept;
    if (m) pthread_cond_broadcast(&m->cond);
}

pa_mainloop_api *pa_threaded_mainloop_get_api(pa_threaded_mainloop *m)
{
    return m ? &m->api : NULL;
}

/* ------------------------------------------------------------------ operation & proplist */

pa_operation_state_t pa_operation_get_state(const pa_operation *o)
{
    return o ? o->state : PA_OPERATION_CANCELLED;
}

void pa_operation_unref(pa_operation *o)
{
    if (!o) return;
    if (--o->ref <= 0) free(o);
}

pa_proplist *pa_proplist_new(void)
{
    return (pa_proplist *)calloc(1, sizeof(pa_proplist));
}

int pa_proplist_sets(pa_proplist *p, const char *key, const char *value)
{
    (void)p; (void)key; (void)value;
    return 0;
}

void pa_proplist_free(pa_proplist *p)
{
    free(p);
}

/* ------------------------------------------------------------------ context */

pa_context *pa_context_new(pa_mainloop_api *mainloop, const char *name)
{
    (void)name;
    pa_context *c = (pa_context *)calloc(1, sizeof(*c));
    if (!c) return NULL;
    c->ref = 1;
    c->ml = mainloop ? (pa_threaded_mainloop *)mainloop->userdata : NULL;
    c->state = PA_CONTEXT_UNCONNECTED;
    c->vol.channels = 2;
    c->vol.values[0] = PA_VOLUME_NORM;
    c->vol.values[1] = PA_VOLUME_NORM;
    return c;
}

void pa_context_unref(pa_context *c)
{
    if (!c) return;
    if (--c->ref <= 0) free(c);
}

void pa_context_set_state_callback(pa_context *c, pa_context_notify_cb_t cb, void *userdata)
{
    if (!c) return;
    c->state_cb = cb;
    c->state_ud = userdata;
}

void pa_context_set_subscribe_callback(pa_context *c, pa_context_subscribe_cb_t cb, void *userdata)
{
    if (!c) return;
    c->sub_cb = cb;
    c->sub_ud = userdata;
}

int pa_context_connect(pa_context *c, const char *server, int flags, const void *api)
{
    (void)server; (void)flags; (void)api;
    if (!c) return -1;
    c->state = PA_CONTEXT_READY;
    if (c->state_cb) c->state_cb(c, c->state_ud);
    if (c->ml) pa_threaded_mainloop_signal(c->ml, 0);
    return 0;
}

void pa_context_disconnect(pa_context *c)
{
    if (!c) return;
    c->state = PA_CONTEXT_TERMINATED;
    if (c->state_cb) c->state_cb(c, c->state_ud);
    if (c->ml) pa_threaded_mainloop_signal(c->ml, 0);
}

pa_context_state_t pa_context_get_state(const pa_context *c)
{
    return c ? c->state : PA_CONTEXT_UNCONNECTED;
}

int pa_context_errno(const pa_context *c)
{
    (void)c;
    return 0;
}

pa_operation *pa_context_subscribe(pa_context *c, int m, pa_context_success_cb_t cb, void *userdata)
{
    (void)m;
    if (cb) cb(c, 1, userdata);
    if (c && c->ml) pa_threaded_mainloop_signal(c->ml, 0);
    return op_done();
}

pa_operation *pa_context_get_sink_input_info(pa_context *c, uint32_t idx, pa_sink_input_info_cb_t cb, void *userdata)
{
    if (c && cb) {
        pa_sink_input_info info;
        memset(&info, 0, sizeof(info));
        info.index = idx;
        info.name = "soloist";
        info.sample_spec.format = PA_SAMPLE_S16LE;
        info.sample_spec.rate = 44100;
        info.sample_spec.channels = 2;
        if (c->active_stream) {
            info.sample_spec = c->active_stream->ss;
            info.corked = c->active_stream->corked;
        }
        info.channel_map.channels = info.sample_spec.channels;
        info.volume = c->vol;
        info.mute = c->muted;
        info.has_volume = 1;
        info.volume_writable = 1;
        cb(c, &info, 0, userdata);
        cb(c, NULL, 1, userdata);
    }
    if (c && c->ml) pa_threaded_mainloop_signal(c->ml, 0);
    return op_done();
}

pa_volume_t pa_cvolume_avg(const pa_cvolume *a);

pa_operation *pa_context_set_sink_input_volume(pa_context *c, uint32_t idx, const pa_cvolume *volume,
                                               pa_context_success_cb_t cb, void *userdata)
{
    (void)idx;
    if (c && volume) {
        c->vol = *volume;
        uint32_t raw = pa_cvolume_avg(volume);
        uint8_t pl[4];
        pl[0] = (uint8_t)(raw & 0xff);
        pl[1] = (uint8_t)((raw >> 8) & 0xff);
        pl[2] = (uint8_t)((raw >> 16) & 0xff);
        pl[3] = (uint8_t)((raw >> 24) & 0xff);
        bridge_send('V', pl, 4);
        if (debug_on()) fprintf(stderr, "soloshim: volume raw %u\n", raw);
    }
    if (cb) cb(c, 1, userdata);
    if (c && c->ml) pa_threaded_mainloop_signal(c->ml, 0);
    return op_done();
}

/* ------------------------------------------------------------------ stream */

static uint32_t next_stream_idx = 1;

pa_stream *pa_stream_new_with_proplist(pa_context *c, const char *name, const pa_sample_spec *ss,
                                       const pa_channel_map *map, pa_proplist *p)
{
    (void)name; (void)p;
    if (!c || !ss) return NULL;
    pa_stream *s = (pa_stream *)calloc(1, sizeof(*s));
    if (!s) return NULL;
    s->ref = 1;
    s->ctx = c;
    c->ref++;
    s->index = __sync_fetch_and_add(&next_stream_idx, 1);
    s->state = PA_STREAM_UNCONNECTED;
    s->ss = *ss;
    if (map) {
        s->cm = *map;
    } else {
        s->cm.channels = ss->channels;
    }
    s->corked = 0;
    return s;
}

pa_stream *pa_stream_new(pa_context *c, const char *name, const pa_sample_spec *ss, const pa_channel_map *map)
{
    return pa_stream_new_with_proplist(c, name, ss, map, NULL);
}

void pa_stream_unref(pa_stream *p)
{
    if (!p) return;
    if (--p->ref <= 0) {
        if (p->ctx) {
            if (p->ctx->active_stream == p) p->ctx->active_stream = NULL;
            pa_context_unref(p->ctx);
        }
        free(p);
    }
}

void pa_stream_set_state_callback(pa_stream *p, pa_stream_notify_cb_t cb, void *userdata)
{
    if (!p) return;
    p->state_cb = cb;
    p->state_ud = userdata;
}

void pa_stream_set_started_callback(pa_stream *p, pa_stream_notify_cb_t cb, void *userdata)
{
    if (!p) return;
    p->started_cb = cb;
    p->started_ud = userdata;
}

void pa_stream_set_underflow_callback(pa_stream *p, pa_stream_notify_cb_t cb, void *userdata)
{
    if (!p) return;
    p->underflow_cb = cb;
    p->underflow_ud = userdata;
}

void pa_stream_set_write_callback(pa_stream *p, pa_stream_request_cb_t cb, void *userdata)
{
    if (!p) return;
    p->write_cb = cb;
    p->write_ud = userdata;
}

static void send_format(const pa_sample_spec *ss)
{
    uint16_t fmt = 1; /* S16LE */
    if (ss->format == PA_SAMPLE_FLOAT32LE) fmt = 2;
    else if (ss->format == PA_SAMPLE_S32LE) fmt = 3;
    uint8_t pl[8];
    uint32_t rate = ss->rate;
    uint16_t ch = ss->channels;
    pl[0] = (uint8_t)(rate & 0xff);
    pl[1] = (uint8_t)((rate >> 8) & 0xff);
    pl[2] = (uint8_t)((rate >> 16) & 0xff);
    pl[3] = (uint8_t)((rate >> 24) & 0xff);
    pl[4] = (uint8_t)(ch & 0xff);
    pl[5] = (uint8_t)((ch >> 8) & 0xff);
    pl[6] = (uint8_t)(fmt & 0xff);
    pl[7] = (uint8_t)((fmt >> 8) & 0xff);
    bridge_send('F', pl, sizeof(pl));
}

int pa_stream_connect_playback(pa_stream *p, const char *dev, const pa_buffer_attr *attr,
                               int flags, const pa_cvolume *volume, pa_stream *sync_stream)
{
    (void)dev; (void)sync_stream;
    if (!p) return -1;
    size_t bps = bytes_per_sec(&p->ss);
    if (attr) {
        p->attr = *attr;
    } else {
        p->attr.tlength = (uint32_t)(bps / 4); /* 250 ms */
        p->attr.maxlength = (uint32_t)(bps / 2);
        p->attr.minreq = (uint32_t)(bps / 50);
    }
    if (p->attr.tlength == (uint32_t)-1 || p->attr.tlength == 0)
        p->attr.tlength = (uint32_t)(bps / 4);

    p->corked = (flags & 0x0001) ? 1 : 0; /* PA_STREAM_START_CORKED = 0x0001 */
    p->started = 0;
    p->write_index = 0;
    p->read_index = 0;
    p->since_underrun = 0;
    p->last_pace_ns = mono_ns();
    p->credit_bytes = (double)(bps / 5); /* 200 ms initial burst */
    p->state = PA_STREAM_READY;
    if (p->ctx) {
        p->ctx->active_stream = p;
        if (volume) p->ctx->vol = *volume;
    }

    send_format(&p->ss);
    uint8_t ck = (uint8_t)p->corked;
    bridge_send('C', &ck, 1);

    if (debug_on()) {
        fprintf(stderr, "soloshim: stream connected rate=%u ch=%u fmt=%d corked=%d\n",
                p->ss.rate, p->ss.channels, (int)p->ss.format, p->corked);
    }

    if (p->state_cb) p->state_cb(p, p->state_ud);
    if (p->ctx && p->ctx->ml) pa_threaded_mainloop_signal(p->ctx->ml, 0);
    return 0;
}

int pa_stream_disconnect(pa_stream *p)
{
    if (!p) return -1;
    p->state = PA_STREAM_TERMINATED;
    bridge_send('D', NULL, 0);
    if (p->state_cb) p->state_cb(p, p->state_ud);
    if (p->ctx && p->ctx->ml) pa_threaded_mainloop_signal(p->ctx->ml, 0);
    return 0;
}

pa_stream_state_t pa_stream_get_state(const pa_stream *p)
{
    return p ? p->state : PA_STREAM_UNCONNECTED;
}

uint32_t pa_stream_get_index(const pa_stream *p)
{
    return p ? p->index : PA_INVALID_INDEX;
}

int pa_stream_is_corked(const pa_stream *p)
{
    return p ? p->corked : 0;
}

pa_operation *pa_stream_cork(pa_stream *p, int b, pa_stream_success_cb_t cb, void *userdata)
{
    if (p) {
        p->corked = b ? 1 : 0;
        p->last_pace_ns = mono_ns();
        uint8_t ck = (uint8_t)p->corked;
        bridge_send('C', &ck, 1);
    }
    if (cb) cb(p, 1, userdata);
    if (p && p->ctx && p->ctx->ml) pa_threaded_mainloop_signal(p->ctx->ml, 0);
    return op_done();
}

pa_operation *pa_stream_flush(pa_stream *p, pa_stream_success_cb_t cb, void *userdata)
{
    if (p) {
        p->read_index = p->write_index;
        p->since_underrun = 0;
        p->last_pace_ns = mono_ns();
        p->credit_bytes = (double)(bytes_per_sec(&p->ss) / 5);
        bridge_send('X', NULL, 0);
    }
    if (cb) cb(p, 1, userdata);
    if (p && p->ctx && p->ctx->ml) pa_threaded_mainloop_signal(p->ctx->ml, 0);
    return op_done();
}

static void advance_pacing(pa_stream *p)
{
    uint64_t now = mono_ns();
    if (!p->last_pace_ns) {
        p->last_pace_ns = now;
        return;
    }
    uint64_t dt_ns = now - p->last_pace_ns;
    p->last_pace_ns = now;

    size_t bps = bytes_per_sec(&p->ss);
    double max_burst = (double)(bps * 2 / 5); /* 400 ms max burst */
    if (!p->corked) {
        /* 1.005x nominal rate: never starves speaker clock, prevents runaway when held */
        double add = ((double)dt_ns / 1e9) * (double)bps * 1.005;
        p->credit_bytes += add;
        if (p->credit_bytes > max_burst) p->credit_bytes = max_burst;

        int64_t advance = (int64_t)(((double)dt_ns / 1e9) * (double)bps);
        int64_t lag = (int64_t)(bps / 10); /* ~100 ms buffered downstream */
        int64_t max_read = p->write_index > lag ? p->write_index - lag : 0;
        p->read_index += advance;
        if (p->read_index > max_read) p->read_index = max_read;
    }
}

size_t pa_stream_writable_size(const pa_stream *pc)
{
    if (!pc || pc->state != PA_STREAM_READY) return 0;
    pa_stream *p = (pa_stream *)pc;
    advance_pacing(p);

    if (!bridge_can_write()) return 0;

    size_t fs = frame_size(&p->ss);
    if (p->credit_bytes < (double)fs) return 0;
    size_t avail = (size_t)p->credit_bytes;
    avail = (avail / fs) * fs;
    if (avail > 16384) avail = (16384 / fs) * fs;
    return avail;
}

static int16_t clamp_s16(float v)
{
    float s = v * 32767.0f;
    if (s > 32767.0f) return 32767;
    if (s < -32768.0f) return -32768;
    return (int16_t)s;
}

int pa_stream_write(pa_stream *p, const void *data, size_t nbytes, pa_free_cb_t free_cb,
                    int64_t offset, pa_seek_mode_t seek)
{
    (void)offset; (void)seek;
    if (!p || !data || nbytes == 0) {
        if (free_cb && data) free_cb((void *)data);
        return 0;
    }

    advance_pacing(p);

    /* Convert to S16LE if needed, otherwise send directly in <=16KB chunks */
    if (p->ss.format == PA_SAMPLE_S16LE) {
        const uint8_t *src = (const uint8_t *)data;
        size_t rem = nbytes;
        while (rem > 0) {
            uint32_t chunk = rem > 16384 ? 16384 : (uint32_t)rem;
            bridge_send('P', src, chunk);
            src += chunk;
            rem -= chunk;
        }
    } else if (p->ss.format == PA_SAMPLE_FLOAT32LE) {
        const float *src = (const float *)data;
        size_t samples = nbytes / sizeof(float);
        int16_t tmp[2048];
        while (samples > 0) {
            size_t n = samples > 2048 ? 2048 : samples;
            for (size_t i = 0; i < n; i++) tmp[i] = clamp_s16(src[i]);
            bridge_send('P', tmp, (uint32_t)(n * sizeof(int16_t)));
            src += n;
            samples -= n;
        }
    } else if (p->ss.format == PA_SAMPLE_S32LE) {
        const int32_t *src = (const int32_t *)data;
        size_t samples = nbytes / sizeof(int32_t);
        int16_t tmp[2048];
        while (samples > 0) {
            size_t n = samples > 2048 ? 2048 : samples;
            for (size_t i = 0; i < n; i++) tmp[i] = (int16_t)(src[i] >> 16);
            bridge_send('P', tmp, (uint32_t)(n * sizeof(int16_t)));
            src += n;
            samples -= n;
        }
    }

    p->write_index += (int64_t)nbytes;
    p->since_underrun += (int64_t)nbytes;
    p->credit_bytes -= (double)nbytes;
    if (p->credit_bytes < 0.0) p->credit_bytes = 0.0;

    if (!p->started && !p->corked) {
        p->started = 1;
        if (p->started_cb) p->started_cb(p, p->started_ud);
    }

    if (free_cb) free_cb((void *)data);
    return 0;
}

pa_operation *pa_stream_update_timing_info(pa_stream *p, pa_stream_success_cb_t cb, void *userdata)
{
    if (p) {
        advance_pacing(p);
        gettimeofday(&p->timing.timestamp, NULL);
        p->timing.synchronized_clocks = 1;
        p->timing.sink_usec = 85000;
        p->timing.configured_sink_usec = 85000;
        p->timing.transport_usec = 2000;
        p->timing.playing = (!p->corked && p->started) ? 1 : 0;
        p->timing.write_index_corrupt = 0;
        p->timing.write_index = p->write_index;
        p->timing.read_index_corrupt = 0;
        p->timing.read_index = p->read_index;
        p->timing.since_underrun = p->since_underrun;
    }
    if (cb) cb(p, 1, userdata);
    if (p && p->ctx && p->ctx->ml) pa_threaded_mainloop_signal(p->ctx->ml, 0);
    return op_done();
}

const pa_timing_info *pa_stream_get_timing_info(pa_stream *p)
{
    if (!p) return NULL;
    advance_pacing(p);
    gettimeofday(&p->timing.timestamp, NULL);
    p->timing.playing = (!p->corked && p->started) ? 1 : 0;
    p->timing.write_index = p->write_index;
    p->timing.read_index = p->read_index;
    p->timing.since_underrun = p->since_underrun;
    return &p->timing;
}

/* ------------------------------------------------------------------ volume, time, util */

pa_cvolume *pa_cvolume_set(pa_cvolume *a, unsigned channels, pa_volume_t v)
{
    if (!a) return NULL;
    if (channels > PA_CHANNELS_MAX) channels = PA_CHANNELS_MAX;
    a->channels = (uint8_t)channels;
    for (unsigned i = 0; i < channels; i++) a->values[i] = v;
    return a;
}

pa_volume_t pa_cvolume_avg(const pa_cvolume *a)
{
    if (!a || a->channels == 0) return PA_VOLUME_MUTED;
    uint64_t sum = 0;
    uint8_t ch = a->channels > PA_CHANNELS_MAX ? PA_CHANNELS_MAX : a->channels;
    for (uint8_t i = 0; i < ch; i++) sum += a->values[i];
    return (pa_volume_t)(sum / ch);
}

struct timeval *pa_gettimeofday(struct timeval *tv)
{
    if (!tv) return NULL;
    gettimeofday(tv, NULL);
    return tv;
}

pa_usec_t pa_timeval_diff(const struct timeval *a, const struct timeval *b)
{
    if (!a || !b) return 0;
    int64_t da = (int64_t)a->tv_sec * 1000000LL + a->tv_usec;
    int64_t db = (int64_t)b->tv_sec * 1000000LL + b->tv_usec;
    return da > db ? (pa_usec_t)(da - db) : (pa_usec_t)(db - da);
}

size_t pa_usec_to_bytes(pa_usec_t t, const pa_sample_spec *spec)
{
    if (!spec) return 0;
    size_t fs = frame_size(spec);
    uint64_t frames = (t * (uint64_t)spec->rate) / 1000000ULL;
    return (size_t)(frames * fs);
}

const char *pa_strerror(int error)
{
    return error == 0 ? "OK" : "PulseAudio shim error";
}
