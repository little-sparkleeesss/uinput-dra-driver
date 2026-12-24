/* Monitor libudev "udev" events (group 2) for subsystem input. */
#include <libudev.h>
#include <poll.h>
#include <stdio.h>
#include <stdlib.h>
#include <string.h>
#include <time.h>
#include <unistd.h>

static long now_ms(void) {
    struct timespec ts; clock_gettime(CLOCK_MONOTONIC, &ts);
    return ts.tv_sec * 1000L + ts.tv_nsec / 1000000L;
}

int main(int argc, char **argv) {
    int duration = 15;
    for (int i = 1; i < argc; i++) {
        if (!strcmp(argv[i], "--duration") && i + 1 < argc) duration = atoi(argv[++i]);
    }
    struct udev *udev = udev_new();
    if (!udev) { fprintf(stderr, "udev_new 失败\n"); return 2; }
    struct udev_monitor *mon = udev_monitor_new_from_netlink(udev, "udev");
    if (!mon) { fprintf(stderr, "udev_monitor_new_from_netlink 失败\n"); return 2; }
    udev_monitor_filter_add_match_subsystem_devtype(mon, "input", NULL);
    if (udev_monitor_enable_receiving(mon) < 0) { fprintf(stderr, "enable_receiving 失败\n"); return 2; }
    int fd = udev_monitor_get_fd(mon);
    printf("LIBUDEV_MON_READY fd=%d\n", fd); fflush(stdout);
    long deadline = now_ms() + duration * 1000L;
    for (;;) {
        long left = deadline - now_ms();
        if (left <= 0) break;
        struct pollfd pfd = { .fd = fd, .events = POLLIN };
        int pr = poll(&pfd, 1, left > 500 ? 500 : (int)left);
        if (pr <= 0) continue;
        if (pfd.revents & POLLIN) {
            struct udev_device *dev = udev_monitor_receive_device(mon);
            if (!dev) continue;
            const char *action = udev_device_get_action(dev);
            const char *sysname = udev_device_get_sysname(dev);
            const char *devnode = udev_device_get_devnode(dev);
            const char *subsys = udev_device_get_subsystem(dev);
            const char *id_input = udev_device_get_property_value(dev, "ID_INPUT");
            const char *id_seat = udev_device_get_property_value(dev, "ID_SEAT");
            printf("LIBUDEV_EVENT action=%s sysname=%s devnode=%s subsystem=%s ID_INPUT=%s ID_SEAT=%s\n",
                   action ? action : "", sysname ? sysname : "", devnode ? devnode : "",
                   subsys ? subsys : "", id_input ? id_input : "", id_seat ? id_seat : "");
            fflush(stdout);
            udev_device_unref(dev);
        }
    }
    udev_monitor_unref(mon); udev_unref(udev);
    return 0;
}
