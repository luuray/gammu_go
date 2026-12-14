//go:build linux && cgo

#ifndef GAMMU_GO_CGO_BRIDGE_H
#define GAMMU_GO_CGO_BRIDGE_H

#include <gammu.h>
#include <stddef.h>

typedef struct {
    char imei[64];
    char imsi[64];
    char phone_number[64];
    char net_code[32];
    char net_name[128];
    int battery_percent;
    int signal_percent;
} gammu_device_info_t;

typedef struct {
    int location;
    int folder;
    char *sender;
    char *smsc;
    int year;
    int month;
    int day;
    int hour;
    int minute;
    int second;
    int sms_class;
    char coding[32];
    unsigned char udh[GSM_MAX_UDH_LENGTH];
    int udh_len;
    int has_udh;
    int udh_ref;
    int part_number;
    int all_parts;
    char *text;
} gammu_sms_part_t;

typedef struct {
    char *decoded_text;
    gammu_sms_part_t *parts;
    int part_count;
} gammu_sms_group_t;

typedef struct {
    gammu_sms_group_t *groups;
    int group_count;
} gammu_sms_batch_t;

void gammu_go_global_init(void);
GSM_Error gammu_go_open(const char *device, const char *connection, const char *model, int debug_enabled, GSM_StateMachine **out_sm);
void gammu_go_close(GSM_StateMachine *s);
GSM_Error gammu_go_read_info(GSM_StateMachine *s, gammu_device_info_t *out_info);
GSM_Error gammu_go_poll_sms(GSM_StateMachine *s, gammu_sms_batch_t *out_batch);
void gammu_go_free_sms_batch(gammu_sms_batch_t *batch);
GSM_Error gammu_go_delete_sms(GSM_StateMachine *s, int location);
GSM_Error gammu_go_send_sms(GSM_StateMachine *s, const char *recipient, const char *utf8_text, int timeout_sec, int *out_parts, int *out_mr);
int gammu_go_is_disconnect_error(GSM_Error err);
const char *gammu_go_error_string(GSM_Error err);

/* Lightweight POSIX termios helpers for AT probing right before GSM_InitConnection. */
int gammu_go_serial_open(const char *device, int baud);
int gammu_go_serial_exec_at(int fd, int cancel_fd, const char *cmd, int timeout_ms, char *out_buf, size_t out_size);
void gammu_go_serial_close(int fd);

#endif /* GAMMU_GO_CGO_BRIDGE_H */
