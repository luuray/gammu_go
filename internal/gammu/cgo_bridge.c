//go:build linux && cgo

#include "cgo_bridge.h"

#include <errno.h>
#include <fcntl.h>
#include <stdio.h>
#include <stdlib.h>
#include <string.h>
#include <poll.h>
#include <termios.h>
#include <time.h>
#include <unistd.h>

static char *gammu_unicode_to_utf8_alloc(const unsigned char *unicode_str) {
    if (unicode_str == NULL) {
        return strdup("");
    }
    size_t ulen = UnicodeLength(unicode_str);
    size_t buf_size = (ulen * 4) + 8;
    char *out = (char *)calloc(1, buf_size);
    if (out == NULL) {
        return NULL;
    }
    EncodeUTF8(out, unicode_str);
    return out;
}

static void gammu_map_coding(GSM_Coding_Type coding, char *dst, size_t dst_len) {
    switch (coding) {
        case SMS_Coding_Unicode_No_Compression:
            snprintf(dst, dst_len, "%s", "Unicode_No_Compression");
            break;
        case SMS_Coding_Unicode_Compression:
            snprintf(dst, dst_len, "%s", "Unicode_Compression");
            break;
        case SMS_Coding_Default_No_Compression:
            snprintf(dst, dst_len, "%s", "Default_No_Compression");
            break;
        case SMS_Coding_Default_Compression:
            snprintf(dst, dst_len, "%s", "Default_Compression");
            break;
        case SMS_Coding_8bit:
            snprintf(dst, dst_len, "%s", "8bit");
            break;
        default:
            snprintf(dst, dst_len, "%s", "Default_No_Compression");
            break;
    }
}

void gammu_go_global_init(void) {
    GSM_InitLocales(NULL);
}

GSM_Error gammu_go_open(const char *device, const char *connection, const char *model, int debug_enabled, GSM_StateMachine **out_sm) {
    if (out_sm == NULL || device == NULL || connection == NULL) {
        return ERR_UNKNOWN;
    }
    *out_sm = NULL;

    GSM_StateMachine *s = GSM_AllocStateMachine();
    if (s == NULL) {
        return ERR_MOREMEMORY;
    }

    /* Keep debug state strictly isolated per state machine to avoid global races across TTY workers. */
    GSM_Debug_Info *di = GSM_GetDebug(s);
    if (di != NULL) {
        GSM_SetDebugGlobal(FALSE, di);
        if (debug_enabled) {
            GSM_SetDebugFileDescriptor(stderr, FALSE, di);
            GSM_SetDebugLevel("textalldate", di);
        } else {
            GSM_SetDebugLevel("nothing", di);
        }
    }

    GSM_Config *cfg = GSM_GetConfig(s, 0);
    if (cfg == NULL) {
        GSM_FreeStateMachine(s);
        return ERR_UNKNOWN;
    }

    free(cfg->Device);
    cfg->Device = strdup(device);
    free(cfg->Connection);
    cfg->Connection = strdup(connection);
    if (cfg->Device == NULL || cfg->Connection == NULL) {
        GSM_FreeStateMachine(s);
        return ERR_MOREMEMORY;
    }

    if (model != NULL && model[0] != '\0') {
        snprintf(cfg->Model, sizeof(cfg->Model), "%s", model);
    } else {
        cfg->Model[0] = '\0';
    }

    GSM_SetConfigNum(s, 1);

    GSM_Error err = GSM_InitConnection(s, 1);
    if (err != ERR_NONE) {
        if (GSM_IsConnected(s)) {
            GSM_TerminateConnection(s);
        }
        GSM_FreeStateMachine(s);
        return err;
    }

    *out_sm = s;
    return ERR_NONE;
}

void gammu_go_close(GSM_StateMachine *s) {
    if (s == NULL) {
        return;
    }
    if (GSM_IsConnected(s)) {
        GSM_TerminateConnection(s);
    }
    GSM_FreeStateMachine(s);
}

int gammu_go_is_disconnect_error(GSM_Error err) {
    switch (err) {
        case ERR_DEVICENOTEXIST:
        case ERR_DEVICEOPENERROR:
        case ERR_DEVICELOCKED:
        case ERR_DEVICEREADERROR:
        case ERR_DEVICEWRITEERROR:
        case ERR_DEVICEPARITYERROR:
        case ERR_DEVICENOTWORK:
        case ERR_DEVICENOPERMISSION:
        case ERR_NOTCONNECTED:
            return 1;
        default:
            return 0;
    }
}

const char *gammu_go_error_string(GSM_Error err) {
    return GSM_ErrorString(err);
}

GSM_Error gammu_go_read_info(GSM_StateMachine *s, gammu_device_info_t *out_info) {
    if (s == NULL || out_info == NULL) {
        return ERR_NOTCONNECTED;
    }
    memset(out_info, 0, sizeof(*out_info));
    out_info->battery_percent = -1;
    out_info->signal_percent = -1;

    GSM_Error err = GSM_GetIMEI(s, out_info->imei);
    if (err != ERR_NONE && gammu_go_is_disconnect_error(err)) {
        return err;
    }

    err = GSM_GetSIMIMSI(s, out_info->imsi);
    if (err != ERR_NONE && gammu_go_is_disconnect_error(err)) {
        return err;
    }

    GSM_SignalQuality sig;
    memset(&sig, 0, sizeof(sig));
    err = GSM_GetSignalQuality(s, &sig);
    if (err == ERR_NONE) {
        out_info->signal_percent = sig.SignalPercent;
    } else if (gammu_go_is_disconnect_error(err)) {
        return err;
    }

    GSM_BatteryCharge bat;
    memset(&bat, 0, sizeof(bat));
    err = GSM_GetBatteryCharge(s, &bat);
    if (err == ERR_NONE) {
        out_info->battery_percent = bat.BatteryPercent;
    } else if (gammu_go_is_disconnect_error(err)) {
        return err;
    }

    GSM_NetworkInfo net;
    memset(&net, 0, sizeof(net));
    err = GSM_GetNetworkInfo(s, &net);
    if (err == ERR_NONE) {
        snprintf(out_info->net_code, sizeof(out_info->net_code), "%s", net.NetworkCode);
        const unsigned char *net_name_u = GSM_GetNetworkName(net.NetworkCode);
        if (net_name_u != NULL) {
            char *utf8_name = gammu_unicode_to_utf8_alloc(net_name_u);
            if (utf8_name != NULL) {
                snprintf(out_info->net_name, sizeof(out_info->net_name), "%s", utf8_name);
                free(utf8_name);
            }
        }
    } else if (gammu_go_is_disconnect_error(err)) {
        return err;
    }

    /* Bonus fallback: read SIM Own Numbers (MEM_ON slot 1) via libgammu phonebook API. */
    GSM_MemoryEntry pbk;
    memset(&pbk, 0, sizeof(pbk));
    pbk.MemoryType = MEM_ON;
    pbk.Location = 1;
    err = GSM_GetMemory(s, &pbk);
    if (err == ERR_NONE) {
        for (int i = 0; i < pbk.EntriesNum; i++) {
            if (pbk.Entries[i].EntryType == PBK_Number_General ||
                pbk.Entries[i].EntryType == PBK_Number_Mobile) {
                char *utf8_num = gammu_unicode_to_utf8_alloc(pbk.Entries[i].Text);
                if (utf8_num != NULL) {
                    if (utf8_num[0] != '\0') {
                        snprintf(out_info->phone_number, sizeof(out_info->phone_number), "%s", utf8_num);
                        free(utf8_num);
                        break;
                    }
                    free(utf8_num);
                }
            }
        }
    } else if (gammu_go_is_disconnect_error(err)) {
        return err;
    }

    return ERR_NONE;
}

static char *gammu_decode_group_text(GSM_StateMachine *s, GSM_MultiSMSMessage *grp) {
    GSM_MultiPartSMSInfo mp_info;
    memset(&mp_info, 0, sizeof(mp_info));

    size_t cap = 512;
    size_t len = 0;
    char *acc = (char *)calloc(1, cap);
    if (acc == NULL) {
        return NULL;
    }

    gboolean decoded = GSM_DecodeMultiPartSMS(GSM_GetDI(s), &mp_info, grp, TRUE);
    if (decoded && mp_info.EntriesNum > 0) {
        for (int i = 0; i < mp_info.EntriesNum; i++) {
            if (mp_info.Entries[i].Buffer != NULL) {
                char *chunk = gammu_unicode_to_utf8_alloc(mp_info.Entries[i].Buffer);
                if (chunk != NULL) {
                    size_t clen = strlen(chunk);
                    if (len + clen + 1 > cap) {
                        cap = (len + clen + 1) * 2;
                        char *grown = (char *)realloc(acc, cap);
                        if (grown == NULL) {
                            free(chunk);
                            GSM_FreeMultiPartSMSInfo(&mp_info);
                            free(acc);
                            return NULL;
                        }
                        acc = grown;
                    }
                    memcpy(acc + len, chunk, clen);
                    len += clen;
                    acc[len] = '\0';
                    free(chunk);
                }
            }
        }
        GSM_FreeMultiPartSMSInfo(&mp_info);
        if (len > 0) {
            return acc;
        }
    } else {
        GSM_FreeMultiPartSMSInfo(&mp_info);
    }

    /* Fallback: concatenate each part's decoded Text directly */
    for (int i = 0; i < grp->Number; i++) {
        char *chunk = gammu_unicode_to_utf8_alloc(grp->SMS[i].Text);
        if (chunk != NULL) {
            size_t clen = strlen(chunk);
            if (len + clen + 1 > cap) {
                cap = (len + clen + 1) * 2;
                char *grown = (char *)realloc(acc, cap);
                if (grown == NULL) {
                    free(chunk);
                    free(acc);
                    return NULL;
                }
                acc = grown;
            }
            memcpy(acc + len, chunk, clen);
            len += clen;
            acc[len] = '\0';
            free(chunk);
        }
    }
    return acc;
}

GSM_Error gammu_go_poll_sms(GSM_StateMachine *s, gammu_sms_batch_t *out_batch) {
    if (s == NULL || out_batch == NULL) {
        return ERR_NOTCONNECTED;
    }
    memset(out_batch, 0, sizeof(*out_batch));

    int raw_cap = 32;
    int raw_count = 0;
    GSM_MultiSMSMessage **raw_list = (GSM_MultiSMSMessage **)calloc((size_t)(raw_cap + 1), sizeof(GSM_MultiSMSMessage *));
    if (raw_list == NULL) {
        return ERR_MOREMEMORY;
    }

    gboolean start = TRUE;
    GSM_Error err = ERR_NONE;
    /* GSM_GetNextSMS uses the previous Location/Folder as its input cursor,
       including when we skip a draft or delivery report. */
    GSM_MultiSMSMessage *cursor = calloc(1, sizeof(*cursor));
    if (cursor == NULL) {
        free(raw_list);
        return ERR_MOREMEMORY;
    }

    while (TRUE) {
        err = GSM_GetNextSMS(s, cursor, start);
        start = FALSE;

        if (err == ERR_EMPTY) {
            err = ERR_NONE;
            break;
        }
        if (err != ERR_NONE) {
            break;
        }

        /* Only collect incoming SMS_Deliver messages; skip drafts (SMS_Submit) and status reports. */
        if (cursor->Number <= 0 || cursor->SMS[0].PDU != SMS_Deliver) {
            continue;
        }

        if (raw_count >= raw_cap) {
            int new_cap = raw_cap * 2;
            GSM_MultiSMSMessage **grown = (GSM_MultiSMSMessage **)realloc(raw_list, (size_t)(new_cap + 1) * sizeof(GSM_MultiSMSMessage *));
            if (grown == NULL) {
                err = ERR_MOREMEMORY;
                break;
            }
            raw_list = grown;
            raw_cap = new_cap;
        }
        GSM_MultiSMSMessage *sms = malloc(sizeof(*sms));
        if (sms == NULL) {
            err = ERR_MOREMEMORY;
            break;
        }
        memcpy(sms, cursor, sizeof(*sms));
        raw_list[raw_count++] = sms;
        raw_list[raw_count] = NULL;
    }
    free(cursor);

    if (err != ERR_NONE || raw_count == 0) {
        for (int i = 0; i < raw_count; i++) {
            free(raw_list[i]);
        }
        free(raw_list);
        return err;
    }

    GSM_MultiSMSMessage **linked = (GSM_MultiSMSMessage **)calloc((size_t)(raw_count + 1), sizeof(GSM_MultiSMSMessage *));
    if (linked == NULL) {
        for (int i = 0; i < raw_count; i++) {
            free(raw_list[i]);
        }
        free(raw_list);
        return ERR_MOREMEMORY;
    }

    err = GSM_LinkSMS(GSM_GetDI(s), raw_list, linked, TRUE);
    if (err != ERR_NONE) {
        for (int i = 0; i < raw_count; i++) {
            free(raw_list[i]);
        }
        free(raw_list);
        free(linked);
        return err;
    }

    int group_count = 0;
    while (linked[group_count] != NULL) {
        group_count++;
    }

    out_batch->groups = (gammu_sms_group_t *)calloc((size_t)group_count, sizeof(gammu_sms_group_t));
    if (out_batch->groups == NULL) {
        err = ERR_MOREMEMORY;
    } else {
        out_batch->group_count = group_count;
        for (int g = 0; g < group_count; g++) {
            GSM_MultiSMSMessage *src = linked[g];
            gammu_sms_group_t *dst = &out_batch->groups[g];
            dst->decoded_text = gammu_decode_group_text(s, src);
            dst->part_count = src->Number;
            if (src->Number > 0) {
                dst->parts = (gammu_sms_part_t *)calloc((size_t)src->Number, sizeof(gammu_sms_part_t));
                if (dst->parts == NULL) {
                    err = ERR_MOREMEMORY;
                    break;
                }
                for (int p = 0; p < src->Number; p++) {
                    GSM_SMSMessage *m = &src->SMS[p];
                    gammu_sms_part_t *dp = &dst->parts[p];
                    dp->location = m->Location;
                    dp->folder = m->Folder;
                    dp->sender = gammu_unicode_to_utf8_alloc(m->Number);
                    dp->smsc = gammu_unicode_to_utf8_alloc(m->SMSC.Number);
                    dp->year = m->DateTime.Year;
                    dp->month = m->DateTime.Month;
                    dp->day = m->DateTime.Day;
                    dp->hour = m->DateTime.Hour;
                    dp->minute = m->DateTime.Minute;
                    dp->second = m->DateTime.Second;
                    dp->sms_class = m->Class;
                    gammu_map_coding(m->Coding, dp->coding, sizeof(dp->coding));
                    if (m->UDH.Type != UDH_NoUDH) {
                        dp->has_udh = 1;
                        dp->udh_len = m->UDH.Length;
                        if (dp->udh_len > GSM_MAX_UDH_LENGTH) {
                            dp->udh_len = GSM_MAX_UDH_LENGTH;
                        }
                        if (dp->udh_len > 0) {
                            memcpy(dp->udh, m->UDH.Text, (size_t)dp->udh_len);
                        }
                        dp->udh_ref = (m->UDH.ID16bit >= 0) ? m->UDH.ID16bit : m->UDH.ID8bit;
                        dp->part_number = m->UDH.PartNumber;
                        dp->all_parts = m->UDH.AllParts;
                    }
                    dp->text = gammu_unicode_to_utf8_alloc(m->Text);
                }
            }
        }
    }

    for (int i = 0; i < group_count; i++) {
        free(linked[i]);
    }
    free(linked);
    for (int i = 0; i < raw_count; i++) {
        free(raw_list[i]);
    }
    free(raw_list);

    if (err != ERR_NONE) {
        gammu_go_free_sms_batch(out_batch);
    }
    return err;
}

void gammu_go_free_sms_batch(gammu_sms_batch_t *batch) {
    if (batch == NULL || batch->groups == NULL) {
        return;
    }
    for (int g = 0; g < batch->group_count; g++) {
        gammu_sms_group_t *grp = &batch->groups[g];
        free(grp->decoded_text);
        if (grp->parts != NULL) {
            for (int p = 0; p < grp->part_count; p++) {
                free(grp->parts[p].sender);
                free(grp->parts[p].smsc);
                free(grp->parts[p].text);
            }
            free(grp->parts);
        }
    }
    free(batch->groups);
    batch->groups = NULL;
    batch->group_count = 0;
}

GSM_Error gammu_go_delete_sms(GSM_StateMachine *s, int location) {
    if (s == NULL) {
        return ERR_NOTCONNECTED;
    }
    GSM_SMSMessage del;
    memset(&del, 0, sizeof(del));
    /* Folder = 0 instructs libgammu AT driver to use flat memory Location indexing. */
    del.Folder = 0;
    del.Location = location;
    return GSM_DeleteSMS(s, &del);
}

typedef struct {
    int done;
    int status;
    int message_ref;
} gammu_send_cb_ctx_t;

static void gammu_send_status_cb(GSM_StateMachine *sm, int status, int mr, void *user_data) {
    (void)sm;
    gammu_send_cb_ctx_t *ctx = (gammu_send_cb_ctx_t *)user_data;
    if (ctx != NULL) {
        ctx->status = status;
        ctx->message_ref = mr;
        ctx->done = 1;
    }
}

GSM_Error gammu_go_send_sms(GSM_StateMachine *s, const char *recipient, const char *utf8_text, int timeout_sec, int *out_parts, int *out_mr) {
    if (s == NULL) {
        return ERR_NOTCONNECTED;
    }
    if (recipient == NULL || recipient[0] == '\0' || utf8_text == NULL) {
        return ERR_UNKNOWN;
    }

    size_t recip_len = strlen(recipient);
    if (recip_len > GSM_MAX_NUMBER_LENGTH) {
        return ERR_UNKNOWN;
    }

    size_t text_len = strlen(utf8_text);
    unsigned char *unicode_buf = (unsigned char *)calloc(1, (text_len + 2) * 4);
    if (unicode_buf == NULL) {
        return ERR_MOREMEMORY;
    }
    DecodeUTF8(unicode_buf, utf8_text, text_len);

    gboolean need_unicode = FALSE;
    for (size_t i = 0; i < text_len; i++) {
        if (((unsigned char)utf8_text[i]) >= 0x80) {
            need_unicode = TRUE;
            break;
        }
    }

    GSM_MultiPartSMSInfo mp_info;
    GSM_ClearMultiPartSMSInfo(&mp_info);
    mp_info.Class = -1;
    mp_info.UnicodeCoding = need_unicode;
    mp_info.EntriesNum = 1;
    mp_info.Entries[0].ID = SMS_ConcatenatedTextLong;
    mp_info.Entries[0].Buffer = unicode_buf;

    GSM_MultiSMSMessage multi_sms;
    memset(&multi_sms, 0, sizeof(multi_sms));

    GSM_Error err = GSM_EncodeMultiPartSMS(GSM_GetDI(s), &mp_info, &multi_sms);
    free(unicode_buf);
    if (err != ERR_NONE) {
        return err;
    }
    if (multi_sms.Number <= 0) {
        return ERR_UNKNOWN;
    }

    GSM_SMSC smsc;
    memset(&smsc, 0, sizeof(smsc));
    smsc.Location = 1;
    GSM_Error smsc_err = GSM_GetSMSC(s, &smsc);
    if (smsc_err != ERR_NONE && gammu_go_is_disconnect_error(smsc_err)) {
        return smsc_err;
    }

    if (timeout_sec <= 0) {
        timeout_sec = 30;
    }

    gammu_send_cb_ctx_t cb_ctx;
    GSM_SetSendSMSStatusCallback(s, gammu_send_status_cb, &cb_ctx);

    int last_mr = -1;
    for (int i = 0; i < multi_sms.Number; i++) {
        if (smsc_err == ERR_NONE) {
            CopyUnicodeString(multi_sms.SMS[i].SMSC.Number, smsc.Number);
        } else {
            multi_sms.SMS[i].SMSC.Location = 1;
        }
        DecodeUTF8(multi_sms.SMS[i].Number, recipient, recip_len);
        multi_sms.SMS[i].PDU = SMS_Submit;

        cb_ctx.done = 0;
        cb_ctx.status = -1;
        cb_ctx.message_ref = -1;

        err = GSM_SendSMS(s, &multi_sms.SMS[i]);
        if (err != ERR_NONE) {
            GSM_SetSendSMSStatusCallback(s, NULL, NULL);
            return err;
        }

        time_t deadline = time(NULL) + (time_t)timeout_sec;
        while (!cb_ctx.done) {
            if (time(NULL) >= deadline) {
                GSM_SetSendSMSStatusCallback(s, NULL, NULL);
                return ERR_TIMEOUT;
            }
            GSM_ReadDevice(s, TRUE);
        }

        if (cb_ctx.status != 0) {
            GSM_SetSendSMSStatusCallback(s, NULL, NULL);
            return ERR_UNKNOWN;
        }
        last_mr = cb_ctx.message_ref;
    }

    GSM_SetSendSMSStatusCallback(s, NULL, NULL);

    if (out_parts != NULL) {
        *out_parts = multi_sms.Number;
    }
    if (out_mr != NULL) {
        *out_mr = last_mr;
    }
    return ERR_NONE;
}

static speed_t gammu_map_baud(int baud) {
    switch (baud) {
        case 9600:
            return B9600;
        case 19200:
            return B19200;
        case 38400:
            return B38400;
        case 57600:
            return B57600;
        case 230400:
            return B230400;
#ifdef B460800
        case 460800:
            return B460800;
#endif
        case 115200:
        default:
            return B115200;
    }
}

static long long gammu_monotonic_ms(void) {
    struct timespec ts;
    if (clock_gettime(CLOCK_MONOTONIC, &ts) != 0) {
        return (long long)time(NULL) * 1000LL;
    }
    return (long long)ts.tv_sec * 1000LL + (long long)(ts.tv_nsec / 1000000L);
}

static int gammu_at_response_complete(const char *buf, size_t len) {
    size_t pos = 0;
    while (pos < len) {
        size_t line_start = pos;
        while (pos < len && buf[pos] != '\n' && buf[pos] != '\r') {
            pos++;
        }
        size_t line_end = pos;
        int has_eol = (pos < len);
        while (pos < len && (buf[pos] == '\n' || buf[pos] == '\r')) {
            pos++;
        }
        if (!has_eol) {
            break;
        }
        size_t line_len = line_end - line_start;
        if ((line_len == 2 && memcmp(buf + line_start, "OK", 2) == 0) ||
            (line_len == 5 && memcmp(buf + line_start, "ERROR", 5) == 0) ||
            (line_len >= 11 && memcmp(buf + line_start, "+CME ERROR:", 11) == 0) ||
            (line_len >= 11 && memcmp(buf + line_start, "+CMS ERROR:", 11) == 0)) {
            return 1;
        }
    }
    return 0;
}

int gammu_go_serial_open(const char *device, int baud) {
    if (device == NULL || device[0] == '\0') {
        return -1;
    }
    int fd = open(device, O_RDWR | O_NOCTTY | O_NONBLOCK);
    if (fd < 0) {
        return -1;
    }

    struct termios tio;
    memset(&tio, 0, sizeof(tio));
    if (tcgetattr(fd, &tio) != 0) {
        close(fd);
        return -1;
    }

    cfmakeraw(&tio);
    tio.c_cflag |= (CLOCAL | CREAD);
    tio.c_cflag &= ~PARENB;
    tio.c_cflag &= ~CSTOPB;
    tio.c_cflag &= ~CSIZE;
    tio.c_cflag |= CS8;
#ifdef CRTSCTS
    tio.c_cflag &= ~CRTSCTS;
#endif
    tio.c_cc[VMIN] = 0;
    tio.c_cc[VTIME] = 0;

    speed_t spd = gammu_map_baud(baud);
    cfsetispeed(&tio, spd);
    cfsetospeed(&tio, spd);

    if (tcsetattr(fd, TCSANOW, &tio) != 0) {
        close(fd);
        return -1;
    }

    tcflush(fd, TCIOFLUSH);
    return fd;
}

/* Closing the write end of the cancellation pipe wakes either phase of the
   command. poll ignores a negative cancel_fd for non-cancellable probes. */
static int serial_wait(int fd, int cancel_fd, short events, long long deadline) {
    struct pollfd fds[] = {{fd, events, 0}, {cancel_fd, POLLIN, 0}};
    for (;;) {
        long long remaining = deadline - gammu_monotonic_ms();
        if (remaining <= 0) return 0;
        int rc = poll(fds, 2, (int)remaining);
        if (rc < 0 && errno == EINTR) continue;
        if (rc <= 0) return rc;
        if (fds[1].revents != 0 || !(fds[0].revents & events)) return -1;
        return 1;
    }
}

int gammu_go_serial_exec_at(int fd, int cancel_fd, const char *cmd, int timeout_ms, char *out_buf, size_t out_size) {
    if (fd < 0 || cmd == NULL || out_buf == NULL || out_size < 2) {
        return -1;
    }
    out_buf[0] = '\0';

    tcflush(fd, TCIFLUSH);

    size_t cmd_len = strlen(cmd);
    char *wire = (char *)malloc(cmd_len + 3);
    if (wire == NULL) {
        return -1;
    }
    memcpy(wire, cmd, cmd_len);
    wire[cmd_len] = '\r';
    wire[cmd_len + 1] = '\n';
    wire[cmd_len + 2] = '\0';

    size_t written = 0;
    size_t total_wire = cmd_len + 2;
    long long deadline = gammu_monotonic_ms() + (timeout_ms > 0 ? timeout_ms : 800);
    while (written < total_wire) {
        if (serial_wait(fd, cancel_fd, POLLOUT, deadline) <= 0) {
            free(wire);
            return -1;
        }
        ssize_t n = write(fd, wire + written, total_wire - written);
        if (n <= 0) {
            if (n < 0 && (errno == EINTR || errno == EAGAIN || errno == EWOULDBLOCK)) {
                continue;
            }
            free(wire);
            return -1;
        }
        written += (size_t)n;
    }
    free(wire);

    size_t total_read = 0;

    while (total_read < out_size - 1) {
        int ready = serial_wait(fd, cancel_fd, POLLIN, deadline);
        if (ready < 0) return -1;
        if (ready == 0) break;

        ssize_t n = read(fd, out_buf + total_read, (out_size - 1) - total_read);
        if (n < 0) {
            if (errno == EINTR || errno == EAGAIN || errno == EWOULDBLOCK) {
                continue;
            }
            return -1;
        }
        if (n == 0) {
            break;
        }
        total_read += (size_t)n;
        out_buf[total_read] = '\0';

        if (gammu_at_response_complete(out_buf, total_read)) {
            break;
        }
    }

    out_buf[total_read] = '\0';
    return (int)total_read;
}

void gammu_go_serial_close(int fd) {
    if (fd >= 0) {
        tcflush(fd, TCIOFLUSH);
        close(fd);
    }
}
