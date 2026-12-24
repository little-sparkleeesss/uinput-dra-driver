/* Minimal headless libinput client using the udev backend.
 * Prints device add/remove events and logs libinput messages. */
#include <errno.h>
#include <fcntl.h>
#include <libinput.h>
#include <libudev.h>
#include <poll.h>
#include <stdio.h>
#include <stdlib.h>
#include <string.h>
#include <time.h>
#include <unistd.h>

static int open_restricted(const char *path, int flags, void *user_data) {
    (void)user_data;
    int fd = open(path, flags | O_CLOEXEC);
    if (fd < 0) {
        printf("LIBINPUT_OPEN_FAIL path=%s errno=%d (%s)\n", path, errno, strerror(errno));
        fflush(stdout);
        return -errno;
    }
    return fd;
}
static void close_restricted(int fd, void *user_data) { (void)user_data; close(fd); }
static const struct libinput_interface iface = { open_restricted, close_restricted };

static void log_handler(struct libinput *li, enum libinput_log_priority pri,
                        const char *fmt, va_list args) {
    (void)li;
    char buf[1024];
    vsnprintf(buf, sizeof(buf), fmt, args);
    for (char *p = buf; *p; p++) if (*p == '\n') *p = ' ';
    printf("LIBINPUT_LOG pri=%d %s\n", (int)pri, buf);
    fflush(stdout);
}

static long now_ms(void) {
    struct timespec ts; clock_gettime(CLOCK_MONOTONIC, &ts);
    return ts.tv_sec * 1000L + ts.tv_nsec / 1000000L;
}

int main(int argc, char **argv) {
    int duration = 15;
    const char *seat = "seat0";
    for (int i = 1; i < argc; i++) {
        if (!strcmp(argv[i], "--duration") && i + 1 < argc) duration = atoi(argv[++i]);
        else if (!strcmp(argv[i], "--seat") && i + 1 < argc) seat = argv[++i];
    }
    struct udev *udev = udev_new();
    if (!udev) { fprintf(stderr, "udev_new 失败\n"); return 2; }
    struct libinput *li = libinput_udev_create_context(&iface, NULL, udev);
    if (!li) { fprintf(stderr, "libinput_udev_create_context 失败\n"); return 2; }
    libinput_log_set_handler(li, log_handler);
    libinput_log_set_priority(li, LIBINPUT_LOG_PRIORITY_INFO);
    if (libinput_udev_assign_seat(li, seat) != 0) {
        fprintf(stderr, "libinput_udev_assign_seat(%s) 失败\n", seat);
        return 2;
    }
    libinput_dispatch(li);
    printf("LIBINPUT_HEADLESS_READY seat=%s\n", seat); fflush(stdout);
    long deadline = now_ms() + duration * 1000L;
    while (now_ms() < deadline) {
        int fd = libinput_get_fd(li);
        struct pollfd pfd = { .fd = fd, .events = POLLIN };
        int pr = poll(&pfd, 1, 500);
        if (pr > 0 && (pfd.revents & POLLIN)) libinput_dispatch(li);
        struct libinput_event *ev;
        while ((ev = libinput_get_event(li)) != NULL) {
            enum libinput_event_type t = libinput_event_get_type(ev);
            if (t == LIBINPUT_EVENT_DEVICE_ADDED || t == LIBINPUT_EVENT_DEVICE_REMOVED) {
                struct libinput_device *dev = libinput_event_get_device(ev);
                const char *name = libinput_device_get_name(dev);
                const char *sysname = libinput_device_get_sysname(dev);
                unsigned vid = libinput_device_get_id_vendor(dev);
                unsigned pid = libinput_device_get_id_product(dev);
                int kb = libinput_device_has_capability(dev, LIBINPUT_DEVICE_CAP_KEYBOARD);
                int ptr = libinput_device_has_capability(dev, LIBINPUT_DEVICE_CAP_POINTER);
                printf("%s name=%s sysname=%s vendor=%04x product=%04x keyboard=%d pointer=%d\n",
                       t == LIBINPUT_EVENT_DEVICE_ADDED ? "LIBINPUT_DEVICE_ADDED" : "LIBINPUT_DEVICE_REMOVED",
                       name ? name : "", sysname ? sysname : "", vid, pid, kb, ptr);
            } else if (t == LIBINPUT_EVENT_KEYBOARD_KEY) {
                struct libinput_event_keyboard *ke = libinput_event_get_keyboard_event(ev);
                printf("LIBINPUT_KEY code=%u state=%d\n",
                       libinput_event_keyboard_get_key(ke),
                       (int)libinput_event_keyboard_get_key_state(ke));
            }
            fflush(stdout);
            libinput_event_destroy(ev);
        }
    }
    libinput_unref(li); udev_unref(udev);
    return 0;
}
