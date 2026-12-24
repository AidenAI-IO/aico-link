// SPDX-License-Identifier: GPL-2.0
/*
 * Copyright (c) 2021 Rockchip Electronics Co. Ltd.
 *
 * lt7911d type-c/DP to MIPI CSI-2 bridge driver.
 *
 * Author: Jianwei Fan <jianwei.fan@rock-chips.com>
 *
 * V0.0X01.0X00 first version.
 * V0.0X01.0X01 add 4K30 support.
 * V0.0X01.0X02 add poll resolution change.
 * V0.0X01.0X03 support GPIO5-gated access and measured CSI rates.
 * V0.0X01.0X04 support receiver-only 1080p60 bring-up without GPIO5.
 *
 */

#include <asm/unaligned.h>
#include <linux/clk.h>
#include <linux/delay.h>
#include <linux/gpio/consumer.h>
#include <linux/hdmi.h>
#include <linux/i2c.h>
#include <linux/interrupt.h>
#include <linux/kernel.h>
#include <linux/module.h>
#include <linux/of_graph.h>
#include <linux/rk-camera-module.h>
#include <linux/slab.h>
#include <linux/timer.h>
#include <linux/v4l2-dv-timings.h>
#include <linux/version.h>
#include <linux/videodev2.h>
#include <linux/workqueue.h>
#include <linux/compat.h>
#include <media/v4l2-controls_rockchip.h>
#include <media/v4l2-ctrls.h>
#include <media/v4l2-device.h>
#include <media/v4l2-dv-timings.h>
#include <media/v4l2-event.h>
#include <media/v4l2-fwnode.h>
#include "lt7911d.h"

#define DRIVER_VERSION			KERNEL_VERSION(0, 0x01, 0x04)

static int debug;
module_param(debug, int, 0644);
MODULE_PARM_DESC(debug, "debug level (0-3)");

#define POLL_INTERVAL_MS	1000

#define LT7911D_LINK_FREQ	400000000
#define LT7911D_PIXEL_RATE	400000000

#ifdef LT7911D_OUT_RGB
#define LT7911D_MEDIA_BUS_FMT		MEDIA_BUS_FMT_BGR888_1X24
#else
#define LT7911D_MEDIA_BUS_FMT		MEDIA_BUS_FMT_UYVY8_2X8
#endif

#define LT7911D_NAME			"LT7911D"

struct lt7911d_state {
	struct v4l2_subdev sd;
	struct media_pad pad;
	struct v4l2_ctrl_handler hdl;
	struct i2c_client *i2c_client;
	struct mutex confctl_mutex;
	struct v4l2_ctrl *detect_tx_5v_ctrl;
	struct v4l2_ctrl *audio_sampling_rate_ctrl;
	struct v4l2_ctrl *audio_present_ctrl;
	struct v4l2_ctrl *link_freq;
	struct v4l2_ctrl *pixel_rate;
	struct delayed_work delayed_work_enable_hotplug;
	struct gpio_desc *gpio5;
	bool fixed_1080p60;
	int signal_error;
	s64 link_hz;
	struct v4l2_dv_timings timings;
	struct clk *xvclk;
	struct gpio_desc *reset_gpio;
	struct gpio_desc *plugin_det_gpio;
	struct gpio_desc *power_gpio;
	struct work_struct work_i2c_poll;
	struct timer_list timer;
	const char *module_facing;
	const char *module_name;
	const char *len_name;
	int video_irq;
	int plugin_irq;
	u32 mbus_fmt_code;
	u8 csi_lanes_in_use;
	u32 module_index;
};

static const struct v4l2_dv_timings_cap lt7911d_timings_cap = {
	.type = V4L2_DV_BT_656_1120,
	.reserved = { 0 },
	V4L2_INIT_BT_TIMINGS(1, 10000, 1, 10000, 0, 400000000,
			V4L2_DV_BT_STD_CEA861 | V4L2_DV_BT_STD_DMT |
			V4L2_DV_BT_STD_GTF | V4L2_DV_BT_STD_CVT,
			V4L2_DV_BT_CAP_PROGRESSIVE |
			V4L2_DV_BT_CAP_REDUCED_BLANKING |
			V4L2_DV_BT_CAP_CUSTOM)
};

struct lt7911d_mode {
	u32 width;
	u32 height;
	struct v4l2_fract max_fps;
	u32 hts_def;
	u32 vts_def;
	u32 exp_def;
};

static const struct lt7911d_mode supported_modes[] = {
	{
		.width = 3840,
		.height = 2160,
		.max_fps = {
			.numerator = 10000,
			.denominator = 300000,
		},
		.hts_def = 4400,
		.vts_def = 2250,
	}, {
		.width = 1920,
		.height = 1080,
		.max_fps = {
			.numerator = 10000,
			.denominator = 600000,
		},
		.hts_def = 2200,
		.vts_def = 1125,
	}, {
		.width = 1280,
		.height = 720,
		.max_fps = {
			.numerator = 10000,
			.denominator = 600000,
		},
		.hts_def = 1650,
		.vts_def = 750,
	}, {
		.width = 720,
		.height = 576,
		.max_fps = {
			.numerator = 10000,
			.denominator = 500000,
		},
		.hts_def = 864,
		.vts_def = 625,
	}, {
		.width = 720,
		.height = 480,
		.max_fps = {
			.numerator = 10000,
			.denominator = 600000,
		},
		.hts_def = 858,
		.vts_def = 525,
	},
};

static inline struct lt7911d_state *to_state(struct v4l2_subdev *sd)
{
	return container_of(sd, struct lt7911d_state, sd);
}

/* This board has no MCU handoff wire. Never poll or claim the I2C bus. */
static int lt7911d_init_timings(struct lt7911d_state *state)
{
	if (state->fixed_1080p60 && (state->gpio5 || state->video_irq ||
				    state->plugin_det_gpio || state->csi_lanes_in_use != 4))
		return -EINVAL;

	/* CIF needs a pad layout even before the first GPIO5 edge. */
	state->timings = (struct v4l2_dv_timings)V4L2_DV_BT_CEA_1920X1080P60;
	state->signal_error = state->fixed_1080p60 ? 0 : -ENOLCK;
	/* 330 MHz selects the tested RV1106 D-PHY settle range, not a measurement. */
	state->link_hz = state->fixed_1080p60 ? 330000000 : LT7911D_LINK_FREQ;
	return 0;
}

/* GPIO5 is high only while the embedded MCU has yielded register access. */
static int lt7911d_window_open(struct lt7911d_state *state)
{
	int level;

	if (state->fixed_1080p60)
		return -EOPNOTSUPP;
	if (!state->gpio5)
		return 0;

	level = gpiod_get_value_cansleep(state->gpio5);
	if (level < 0)
		return level;
	return level ? 0 : -EAGAIN;
}

static int lt7911d_write(struct lt7911d_state *state, u16 reg, u8 value)
{
	struct i2c_client *client = state->i2c_client;
	int ret;

	/* Always allow the handoff back to the MCU, even after an error. */
	if (reg != I2C_EN_REG || value != I2C_DISABLE) {
		ret = lt7911d_window_open(state);
		if (ret)
			return ret;
	}

	ret = i2c_smbus_write_byte_data(client, 0xff, reg >> 8);
	if (ret)
		return ret;
	return i2c_smbus_write_byte_data(client, reg & 0xff, value);
}

static int lt7911d_read(struct lt7911d_state *state, u16 reg, u8 *data, u8 len)
{
	struct i2c_client *client = state->i2c_client;
	int ret;

	ret = lt7911d_window_open(state);
	if (ret)
		return ret;
	ret = i2c_smbus_write_byte_data(client, 0xff, reg >> 8);
	if (ret)
		return ret;
	ret = i2c_smbus_read_i2c_block_data(client, reg & 0xff, len, data);
	if (ret < 0)
		return ret;
	return ret == len ? 0 : -EIO;
}

static int lt7911d_locked(struct lt7911d_state *state)
{
	u8 pcr, pll;
	int ret;

	ret = lt7911d_read(state, PCR_STATUS, &pcr, 1);
	if (ret)
		return ret;
	if (!(pcr & HSYNC_RELEASE) || (pcr & SIGNAL_LOST))
		return -ENOLCK;
	ret = lt7911d_read(state, PLL_STATUS, &pll, 1);
	if (ret)
		return ret;
	return (pll & PLL_LOCKS) == PLL_LOCKS ? 0 : -ENOLCK;
}

static int lt7911d_measure(struct lt7911d_state *state, u8 selector, u32 *khz)
{
	u8 freq[3];
	int ret;

	ret = lt7911d_write(state, FM_CLK_SEL, selector);
	if (ret)
		return ret;
	usleep_range(10000, 11000);
	ret = lt7911d_read(state, FREQ_METER_H, freq, sizeof(freq));
	if (ret)
		return ret;

	*khz = ((freq[0] & 0xf) << 16) | get_unaligned_be16(freq + 1);
	return *khz ? 0 : -ENOLCK;
}

static int lt7911d_read_video(struct lt7911d_state *state,
			      struct v4l2_dv_timings *timings, u32 *link_hz,
			      u32 *audio_hz)
{
	struct v4l2_bt_timings *bt = &timings->bt;
	u8 data[VTOTAL_L - VS + 1], audio[4];
	u32 khz, htotal, vtotal;
	int ret;

	ret = lt7911d_locked(state);
	if (ret)
		return ret;
	ret = lt7911d_write(state, RG_MK_PRESET_SEL, SOURCE_DP_RX);
	if (ret)
		return ret;
	ret = lt7911d_measure(state, AD_HALF_PIX_CLK, &khz);
	if (ret)
		return ret;
	bt->pixelclock = khz * 2000;

	/* D286..D29F is big endian. Horizontal counters count pixel pairs. */
	ret = lt7911d_read(state, VS, data, sizeof(data));
	if (ret)
		return ret;
	timings->type = V4L2_DV_BT_656_1120;
	bt->interlaced = V4L2_DV_PROGRESSIVE;
	bt->width = get_unaligned_be16(data + (HACT_H - VS)) * 2;
	bt->height = get_unaligned_be16(data + (VACT_H - VS));
	bt->hsync = get_unaligned_be16(data + (HS_H - VS)) * 2;
	bt->hbackporch = get_unaligned_be16(data + (HBP_H - VS)) * 2;
	bt->hfrontporch = get_unaligned_be16(data + (HFP_H - VS)) * 2;
	bt->vsync = data[0];
	bt->vbackporch = data[VBP - VS];
	bt->vfrontporch = data[VFP - VS];

	htotal = get_unaligned_be16(data + (HTOTAL_H - VS)) * 2;
	vtotal = get_unaligned_be16(data + (VTOTAL_H - VS));
	if (!bt->width || !bt->height || !bt->hsync || !bt->vsync ||
	    V4L2_DV_BT_FRAME_WIDTH(bt) != htotal ||
	    V4L2_DV_BT_FRAME_HEIGHT(bt) != vtotal ||
	    bt->pixelclock < (u64)htotal * vtotal)
		return -ENOLCK;

	ret = lt7911d_measure(state, AD_BYTE_CLK, &khz);
	if (ret)
		return ret;
	/* DDR clock lane runs at four times the measured byte clock. */
	if (khz > 187500)
		return -ERANGE;
	*link_hz = khz * 4000;

	ret = lt7911d_read(state, AUDIO_FS, audio, sizeof(audio));
	if (ret)
		return ret;
	*audio_hz = (audio[3] & ACR_LOCK) ? audio[0] * 1000 : 0;
	return lt7911d_locked(state);
}

static int lt7911d_sample(struct lt7911d_state *state,
			  struct v4l2_dv_timings *timings,
			  u32 *link_hz, u32 *audio_hz)
{
	u8 id[2];
	int ret, release;

	ret = lt7911d_window_open(state);
	if (ret)
		return ret;
	ret = lt7911d_write(state, I2C_EN_REG, I2C_ENABLE);
	if (!ret)
		ret = lt7911d_read(state, CHIPID_REG, id, sizeof(id));
	if (!ret && get_unaligned_be16(id) != LT7911D_CHIPID)
		ret = -ENODEV;
	if (!ret && timings)
		ret = lt7911d_read_video(state, timings, link_hz, audio_hz);

	release = lt7911d_write(state, I2C_EN_REG, I2C_DISABLE);
	if (release)
		release = lt7911d_write(state, I2C_EN_REG, I2C_DISABLE);
	return release ?: ret;
}

static inline bool tx_5v_power_present(struct v4l2_subdev *sd)
{
	bool ret;
	int val, i, cnt;
	struct lt7911d_state *lt7911d = to_state(sd);

	/* if not use plugin det gpio */
	if (!lt7911d->plugin_det_gpio)
		return true;

	cnt = 0;
	for (i = 0; i < 5; i++) {
		val = gpiod_get_value(lt7911d->plugin_det_gpio);
		if (val > 0)
			cnt++;
		usleep_range(500, 600);
	}

	ret = (cnt >= 3) ? true : false;
	v4l2_dbg(1, debug, sd, "%s: %d\n", __func__, ret);

	return ret;
}

static bool lt7911d_rcv_supported_res(struct v4l2_subdev *sd, u32 width,
		u32 height)
{
	u32 i;

	for (i = 0; i < ARRAY_SIZE(supported_modes); i++) {
		if ((supported_modes[i].width == width) &&
		    (supported_modes[i].height == height)) {
			break;
		}
	}

	if (i == ARRAY_SIZE(supported_modes)) {
		v4l2_err(sd, "%s do not support res wxh: %dx%d\n", __func__,
				width, height);
		return false;
	} else {
		return true;
	}
}

static void lt7911d_delayed_work_enable_hotplug(struct work_struct *work)
{
	struct delayed_work *dwork = to_delayed_work(work);
	struct lt7911d_state *lt7911d = container_of(dwork,
			struct lt7911d_state, delayed_work_enable_hotplug);
	struct v4l2_subdev *sd = &lt7911d->sd;

	v4l2_ctrl_s_ctrl(lt7911d->detect_tx_5v_ctrl, tx_5v_power_present(sd));
}

static void lt7911d_format_change(struct v4l2_subdev *sd)
{
	struct lt7911d_state *state = to_state(sd);
	struct v4l2_dv_timings timings = {};
	const struct v4l2_event event = {
		.type = V4L2_EVENT_SOURCE_CHANGE,
		.u.src_change.changes = V4L2_EVENT_SRC_CH_RESOLUTION,
	};
	u32 link_hz, audio_hz;
	bool changed;
	int ret;

	mutex_lock(&state->confctl_mutex);
	ret = lt7911d_sample(state, &timings, &link_hz, &audio_hz);
	if (!ret && (!lt7911d_rcv_supported_res(sd, timings.bt.width,
						timings.bt.height) ||
		     !v4l2_valid_dv_timings(&timings, &lt7911d_timings_cap,
					    NULL, NULL)))
		ret = -ERANGE;

	changed = !!ret != !!state->signal_error;
	if (!ret) {
		changed |= !v4l2_match_dv_timings(&state->timings, &timings,
						   10000, false);
		state->timings = timings;
		WRITE_ONCE(state->link_hz, link_hz);
		v4l2_ctrl_s_ctrl_int64(state->pixel_rate, timings.bt.pixelclock);
	} else {
		audio_hz = 0;
		v4l2_ctrl_s_ctrl_int64(state->pixel_rate, 0);
		if (ret != -ENOLCK)
			dev_warn_ratelimited(&state->i2c_client->dev,
					     "video sample failed: %d\n", ret);
	}
	state->signal_error = ret;
	v4l2_ctrl_s_ctrl(state->audio_sampling_rate_ctrl, audio_hz);
	v4l2_ctrl_s_ctrl(state->audio_present_ctrl, !!audio_hz);
	if (!state->plugin_det_gpio)
		v4l2_ctrl_s_ctrl(state->detect_tx_5v_ctrl, !ret);
	mutex_unlock(&state->confctl_mutex);

	if (changed && sd->devnode)
		v4l2_subdev_notify_event(sd, &event);
}

static irqreturn_t lt7911d_res_change_irq_handler(int irq, void *dev_id)
{
	struct lt7911d_state *state = dev_id;

	/* Start immediately in the IRQ thread. GPIO5 defaults to a 200 ms pulse. */
	lt7911d_format_change(&state->sd);
	return IRQ_HANDLED;
}

static irqreturn_t plugin_detect_irq_handler(int irq, void *dev_id)
{
	struct lt7911d_state *lt7911d = dev_id;

	/* control hpd output level after 25ms */
	schedule_delayed_work(&lt7911d->delayed_work_enable_hotplug,
			HZ / 40);

	return IRQ_HANDLED;
}

static void lt7911d_irq_poll_timer(struct timer_list *t)
{
	struct lt7911d_state *lt7911d = from_timer(lt7911d, t, timer);

	schedule_work(&lt7911d->work_i2c_poll);
	mod_timer(&lt7911d->timer, jiffies + msecs_to_jiffies(POLL_INTERVAL_MS));
}

static void lt7911d_work_i2c_poll(struct work_struct *work)
{
	struct lt7911d_state *lt7911d = container_of(work,
			struct lt7911d_state, work_i2c_poll);
	struct v4l2_subdev *sd = &lt7911d->sd;

	lt7911d_format_change(sd);
}

static int lt7911d_subscribe_event(struct v4l2_subdev *sd, struct v4l2_fh *fh,
				    struct v4l2_event_subscription *sub)
{
	switch (sub->type) {
	case V4L2_EVENT_SOURCE_CHANGE:
		return v4l2_src_change_event_subdev_subscribe(sd, fh, sub);
	case V4L2_EVENT_CTRL:
		return v4l2_ctrl_subdev_subscribe_event(sd, fh, sub);
	default:
		return -EINVAL;
	}
}

static int lt7911d_g_input_status(struct v4l2_subdev *sd, u32 *status)
{
	struct lt7911d_state *state = to_state(sd);

	mutex_lock(&state->confctl_mutex);
	*status = state->signal_error ? V4L2_IN_ST_NO_SIGNAL : 0;
	mutex_unlock(&state->confctl_mutex);
	return 0;
}

static int lt7911d_s_dv_timings(struct v4l2_subdev *sd,
				 struct v4l2_dv_timings *timings)
{
	struct lt7911d_state *state = to_state(sd);
	int ret;

	/* The source owns the mode. Reject a stale QUERY/SET pair. */
	mutex_lock(&state->confctl_mutex);
	ret = state->signal_error;
	if (!ret && !v4l2_match_dv_timings(&state->timings, timings, 10000, false))
		ret = -ERANGE;
	mutex_unlock(&state->confctl_mutex);
	return ret;
}

static int lt7911d_g_dv_timings(struct v4l2_subdev *sd,
				struct v4l2_dv_timings *timings)
{
	struct lt7911d_state *state = to_state(sd);
	int ret;

	mutex_lock(&state->confctl_mutex);
	ret = state->signal_error;
	if (ret)
		memset(timings, 0, sizeof(*timings));
	else
		*timings = state->timings;
	mutex_unlock(&state->confctl_mutex);
	return ret;
}

static int lt7911d_enum_dv_timings(struct v4l2_subdev *sd,
				struct v4l2_enum_dv_timings *timings)
{
	if (timings->pad != 0)
		return -EINVAL;

	return v4l2_enum_dv_timings_cap(timings,
			&lt7911d_timings_cap, NULL, NULL);
}

static int lt7911d_dv_timings_cap(struct v4l2_subdev *sd,
				struct v4l2_dv_timings_cap *cap)
{
	if (cap->pad != 0)
		return -EINVAL;

	*cap = lt7911d_timings_cap;

	return 0;
}

static int lt7911d_g_mbus_config(struct v4l2_subdev *sd,
			unsigned int pad, struct v4l2_mbus_config *cfg)
{
	struct lt7911d_state *lt7911d = to_state(sd);

	cfg->type = V4L2_MBUS_CSI2_DPHY;
	cfg->flags = V4L2_MBUS_CSI2_NONCONTINUOUS_CLOCK |
			V4L2_MBUS_CSI2_CHANNEL_0;

	switch (lt7911d->csi_lanes_in_use) {
	case 1:
		cfg->flags |= V4L2_MBUS_CSI2_1_LANE;
		break;
	case 2:
		cfg->flags |= V4L2_MBUS_CSI2_2_LANE;
		break;
	case 3:
		cfg->flags |= V4L2_MBUS_CSI2_3_LANE;
		break;
	case 4:
		cfg->flags |= V4L2_MBUS_CSI2_4_LANE;
		break;

	default:
		return -EINVAL;
	}

	return 0;
}

static int lt7911d_s_stream(struct v4l2_subdev *sd, int enable)
{
	struct lt7911d_state *state = to_state(sd);
	int ret = 0;

	/* Non-continuous CSI output is controlled by the bridge firmware. */
	mutex_lock(&state->confctl_mutex);
	if (enable)
		ret = state->signal_error;
	mutex_unlock(&state->confctl_mutex);
	return ret;
}

static int lt7911d_enum_mbus_code(struct v4l2_subdev *sd,
			struct v4l2_subdev_pad_config *cfg,
			struct v4l2_subdev_mbus_code_enum *code)
{
	switch (code->index) {
	case 0:
		code->code = LT7911D_MEDIA_BUS_FMT;
		break;

	default:
		return -EINVAL;
	}

	return 0;
}

static int lt7911d_enum_frame_sizes(struct v4l2_subdev *sd,
				   struct v4l2_subdev_pad_config *cfg,
				   struct v4l2_subdev_frame_size_enum *fse)
{
	if (fse->index >= ARRAY_SIZE(supported_modes))
		return -EINVAL;

	if (fse->code != LT7911D_MEDIA_BUS_FMT)
		return -EINVAL;

	fse->min_width  = supported_modes[fse->index].width;
	fse->max_width  = supported_modes[fse->index].width;
	fse->max_height = supported_modes[fse->index].height;
	fse->min_height = supported_modes[fse->index].height;

	return 0;
}

static int lt7911d_get_fmt(struct v4l2_subdev *sd,
			struct v4l2_subdev_pad_config *cfg,
			struct v4l2_subdev_format *format)
{
	struct lt7911d_state *lt7911d = to_state(sd);

	mutex_lock(&lt7911d->confctl_mutex);
	format->format.code = lt7911d->mbus_fmt_code;
	format->format.width = lt7911d->timings.bt.width;
	format->format.height = lt7911d->timings.bt.height;
	format->format.field =
		lt7911d->timings.bt.interlaced ?
		V4L2_FIELD_INTERLACED : V4L2_FIELD_NONE;
	format->format.colorspace = V4L2_COLORSPACE_SRGB;
	mutex_unlock(&lt7911d->confctl_mutex);

	v4l2_dbg(1, debug, sd, "%s: fmt code:%d, w:%d, h:%d, field code:%d\n",
			__func__, format->format.code, format->format.width,
			format->format.height, format->format.field);

	return 0;
}

static int lt7911d_enum_frame_interval(struct v4l2_subdev *sd,
				struct v4l2_subdev_pad_config *cfg,
				struct v4l2_subdev_frame_interval_enum *fie)
{
	if (fie->index >= ARRAY_SIZE(supported_modes))
		return -EINVAL;

	fie->code = LT7911D_MEDIA_BUS_FMT;

	fie->width = supported_modes[fie->index].width;
	fie->height = supported_modes[fie->index].height;
	fie->interval = supported_modes[fie->index].max_fps;

	return 0;
}

static int lt7911d_set_fmt(struct v4l2_subdev *sd,
			struct v4l2_subdev_pad_config *cfg,
			struct v4l2_subdev_format *format)
{
	if (format->format.code != LT7911D_MEDIA_BUS_FMT)
		return -EINVAL;

	return lt7911d_get_fmt(sd, cfg, format);
}

static int lt7911d_g_frame_interval(struct v4l2_subdev *sd,
			struct v4l2_subdev_frame_interval *fi)
{
	struct lt7911d_state *state = to_state(sd);
	const struct v4l2_bt_timings *bt = &state->timings.bt;

	mutex_lock(&state->confctl_mutex);
	/* CIF multiplies the numerator by 1000000 in 32-bit arithmetic. */
	fi->interval.numerator = 1000;
	fi->interval.denominator = DIV_ROUND_CLOSEST_ULL(bt->pixelclock * 1000,
			V4L2_DV_BT_FRAME_WIDTH(bt) * V4L2_DV_BT_FRAME_HEIGHT(bt));
	mutex_unlock(&state->confctl_mutex);
	return 0;
}

static void lt7911d_get_module_inf(struct lt7911d_state *lt7911d,
				  struct rkmodule_inf *inf)
{
	memset(inf, 0, sizeof(*inf));
	strscpy(inf->base.sensor, LT7911D_NAME, sizeof(inf->base.sensor));
	strscpy(inf->base.module, lt7911d->module_name, sizeof(inf->base.module));
	strscpy(inf->base.lens, lt7911d->len_name, sizeof(inf->base.lens));
}

static long lt7911d_ioctl(struct v4l2_subdev *sd, unsigned int cmd, void *arg)
{
	struct lt7911d_state *lt7911d = to_state(sd);
	long ret = 0;

	switch (cmd) {
	case RKMODULE_GET_MODULE_INFO:
		lt7911d_get_module_inf(lt7911d, (struct rkmodule_inf *)arg);
		break;
	case RKMODULE_GET_HDMI_MODE:
		*(int *)arg = RKMODULE_HDMIIN_MODE;
		break;
	default:
		ret = -ENOIOCTLCMD;
		break;
	}

	return ret;
}

#ifdef CONFIG_COMPAT
static long lt7911d_compat_ioctl32(struct v4l2_subdev *sd,
				  unsigned int cmd, unsigned long arg)
{
	void __user *up = compat_ptr(arg);
	struct rkmodule_inf *inf;
	long ret;
	int *seq;

	switch (cmd) {
	case RKMODULE_GET_MODULE_INFO:
		inf = kzalloc(sizeof(*inf), GFP_KERNEL);
		if (!inf) {
			ret = -ENOMEM;
			return ret;
		}

		ret = lt7911d_ioctl(sd, cmd, inf);
		if (!ret) {
			ret = copy_to_user(up, inf, sizeof(*inf));
			if (ret)
				ret = -EFAULT;
		}
		kfree(inf);
		break;
	case RKMODULE_GET_HDMI_MODE:
		seq = kzalloc(sizeof(*seq), GFP_KERNEL);
		if (!seq) {
			ret = -ENOMEM;
			return ret;
		}

		ret = lt7911d_ioctl(sd, cmd, seq);
		if (!ret) {
			ret = copy_to_user(up, seq, sizeof(*seq));
			if (ret)
				ret = -EFAULT;
		}
		kfree(seq);
		break;
	default:
		ret = -ENOIOCTLCMD;
		break;
	}

	return ret;
}
#endif

static const struct v4l2_subdev_core_ops lt7911d_core_ops = {
	.subscribe_event = lt7911d_subscribe_event,
	.unsubscribe_event = v4l2_event_subdev_unsubscribe,
	.ioctl = lt7911d_ioctl,
#ifdef CONFIG_COMPAT
	.compat_ioctl32 = lt7911d_compat_ioctl32,
#endif
};

static const struct v4l2_subdev_video_ops lt7911d_video_ops = {
	.g_input_status = lt7911d_g_input_status,
	.s_dv_timings = lt7911d_s_dv_timings,
	.g_dv_timings = lt7911d_g_dv_timings,
	.query_dv_timings = lt7911d_g_dv_timings,
	.s_stream = lt7911d_s_stream,
	.g_frame_interval = lt7911d_g_frame_interval,
};

static const struct v4l2_subdev_pad_ops lt7911d_pad_ops = {
	.enum_mbus_code = lt7911d_enum_mbus_code,
	.enum_frame_size = lt7911d_enum_frame_sizes,
	.enum_frame_interval = lt7911d_enum_frame_interval,
	.set_fmt = lt7911d_set_fmt,
	.get_fmt = lt7911d_get_fmt,
	.enum_dv_timings = lt7911d_enum_dv_timings,
	.dv_timings_cap = lt7911d_dv_timings_cap,
	.get_mbus_config = lt7911d_g_mbus_config,
};

static const struct v4l2_subdev_ops lt7911d_ops = {
	.core = &lt7911d_core_ops,
	.video = &lt7911d_video_ops,
	.pad = &lt7911d_pad_ops,
};

static const struct v4l2_ctrl_config lt7911d_ctrl_audio_sampling_rate = {
	.id = RK_V4L2_CID_AUDIO_SAMPLING_RATE,
	.name = "Audio sampling rate",
	.type = V4L2_CTRL_TYPE_INTEGER,
	.min = 0,
	.max = 768000,
	.step = 1,
	.def = 0,
	.flags = V4L2_CTRL_FLAG_READ_ONLY,
};

static const struct v4l2_ctrl_config lt7911d_ctrl_audio_present = {
	.id = RK_V4L2_CID_AUDIO_PRESENT,
	.name = "Audio present",
	.type = V4L2_CTRL_TYPE_BOOLEAN,
	.min = 0,
	.max = 1,
	.step = 1,
	.def = 0,
	.flags = V4L2_CTRL_FLAG_READ_ONLY,
};

static int lt7911d_init_v4l2_ctrls(struct lt7911d_state *lt7911d)
{
	struct v4l2_subdev *sd;
	int ret;

	sd = &lt7911d->sd;
	ret = v4l2_ctrl_handler_init(&lt7911d->hdl, 5);
	if (ret)
		return ret;

	lt7911d->link_freq = v4l2_ctrl_new_int_menu(&lt7911d->hdl, NULL,
			V4L2_CID_LINK_FREQ, 0, 0, &lt7911d->link_hz);
	lt7911d->pixel_rate = v4l2_ctrl_new_std(&lt7911d->hdl, NULL,
			V4L2_CID_PIXEL_RATE,
			0, LT7911D_PIXEL_RATE, 1,
			lt7911d->fixed_1080p60 ? lt7911d->timings.bt.pixelclock : 0);

	lt7911d->detect_tx_5v_ctrl = v4l2_ctrl_new_std(&lt7911d->hdl,
			NULL, V4L2_CID_DV_RX_POWER_PRESENT,
			0, 1, 0, 0);

	lt7911d->audio_sampling_rate_ctrl =
		v4l2_ctrl_new_custom(&lt7911d->hdl,
				&lt7911d_ctrl_audio_sampling_rate, NULL);
	lt7911d->audio_present_ctrl = v4l2_ctrl_new_custom(&lt7911d->hdl,
			&lt7911d_ctrl_audio_present, NULL);

	sd->ctrl_handler = &lt7911d->hdl;
	if (lt7911d->hdl.error) {
		ret = lt7911d->hdl.error;
		v4l2_err(sd, "cfg v4l2 ctrls failed! ret:%d\n", ret);
		return ret;
	}

	lt7911d->link_freq->flags |= V4L2_CTRL_FLAG_READ_ONLY;
	if (lt7911d->plugin_det_gpio)
		v4l2_ctrl_s_ctrl(lt7911d->detect_tx_5v_ctrl,
				 tx_5v_power_present(sd));

	return 0;
}

#ifdef CONFIG_OF
static int lt7911d_probe_of(struct lt7911d_state *lt7911d)
{
	struct device *dev = &lt7911d->i2c_client->dev;
	struct device_node *node = dev->of_node;
	struct v4l2_fwnode_endpoint endpoint = { .bus_type = 0 };
	struct device_node *ep;
	int ret;

	ret = of_property_read_u32(node, RKMODULE_CAMERA_MODULE_INDEX,
			&lt7911d->module_index);
	ret |= of_property_read_string(node, RKMODULE_CAMERA_MODULE_FACING,
			&lt7911d->module_facing);
	ret |= of_property_read_string(node, RKMODULE_CAMERA_MODULE_NAME,
			&lt7911d->module_name);
	ret |= of_property_read_string(node, RKMODULE_CAMERA_LENS_NAME,
			&lt7911d->len_name);
	if (ret) {
		dev_err(dev, "could not get module information!\n");
		return -EINVAL;
	}

	lt7911d->power_gpio = devm_gpiod_get_optional(dev, "power",
			GPIOD_OUT_LOW);
	if (IS_ERR(lt7911d->power_gpio)) {
		dev_err(dev, "failed to get power gpio\n");
		ret = PTR_ERR(lt7911d->power_gpio);
		return ret;
	}

	lt7911d->reset_gpio = devm_gpiod_get_optional(dev, "reset",
			GPIOD_OUT_HIGH);
	if (IS_ERR(lt7911d->reset_gpio)) {
		dev_err(dev, "failed to get reset gpio\n");
		ret = PTR_ERR(lt7911d->reset_gpio);
		return ret;
	}

	lt7911d->plugin_det_gpio = devm_gpiod_get_optional(dev, "plugin-det",
			GPIOD_IN);
	if (IS_ERR(lt7911d->plugin_det_gpio)) {
		dev_err(dev, "failed to get plugin det gpio\n");
		ret = PTR_ERR(lt7911d->plugin_det_gpio);
		return ret;
	}

	lt7911d->gpio5 = devm_gpiod_get_optional(dev, "gpio5", GPIOD_IN);
	if (IS_ERR(lt7911d->gpio5))
		return PTR_ERR(lt7911d->gpio5);
	if (lt7911d->gpio5) {
		ret = gpiod_to_irq(lt7911d->gpio5);
		if (ret <= 0)
			return ret ?: -EINVAL;
		lt7911d->video_irq = ret;
	}

	ep = of_graph_get_next_endpoint(dev->of_node, NULL);
	if (!ep) {
		dev_err(dev, "missing endpoint node\n");
		return -EINVAL;
	}

	ret = v4l2_fwnode_endpoint_alloc_parse(of_fwnode_handle(ep), &endpoint);
	if (ret) {
		dev_err(dev, "failed to parse endpoint\n");
		goto put_node;
	}

	if (endpoint.bus_type != V4L2_MBUS_CSI2_DPHY ||
			endpoint.bus.mipi_csi2.num_data_lanes == 0 ||
			endpoint.bus.mipi_csi2.num_data_lanes > 4) {
		dev_err(dev, "missing CSI-2 properties in endpoint\n");
		ret = -EINVAL;
		goto free_endpoint;
	}

	lt7911d->xvclk = devm_clk_get_optional(dev, "xvclk");
	if (IS_ERR(lt7911d->xvclk)) {
		ret = PTR_ERR(lt7911d->xvclk);
		goto free_endpoint;
	}

	ret = clk_prepare_enable(lt7911d->xvclk);
	if (ret) {
		dev_err(dev, "Failed! to enable xvclk\n");
		goto free_endpoint;
	}

	lt7911d->csi_lanes_in_use = endpoint.bus.mipi_csi2.num_data_lanes;

	if (lt7911d->power_gpio)
		gpiod_set_value_cansleep(lt7911d->power_gpio, 1);
	if (lt7911d->reset_gpio) {
		usleep_range(2000, 3000);
		gpiod_set_value_cansleep(lt7911d->reset_gpio, 0);
	}

	ret = 0;

free_endpoint:
	v4l2_fwnode_endpoint_free(&endpoint);
put_node:
	of_node_put(ep);
	return ret;
}
#else
static inline int lt7911d_probe_of(struct lt7911d_state *state)
{
	return -ENODEV;
}
#endif
static int lt7911d_probe(struct i2c_client *client,
			  const struct i2c_device_id *id)
{
	struct lt7911d_state *lt7911d;
	struct v4l2_subdev *sd;
	struct device *dev = &client->dev;
	char facing[2];
	int err;

	dev_info(dev, "driver version: %02x.%02x.%02x",
		DRIVER_VERSION >> 16,
		(DRIVER_VERSION & 0xff00) >> 8,
		DRIVER_VERSION & 0x00ff);

	if (!i2c_check_functionality(client->adapter, I2C_FUNC_SMBUS_WRITE_BYTE_DATA |
				     I2C_FUNC_SMBUS_READ_I2C_BLOCK))
		return -EOPNOTSUPP;

	lt7911d = devm_kzalloc(dev, sizeof(struct lt7911d_state), GFP_KERNEL);
	if (!lt7911d)
		return -ENOMEM;

	sd = &lt7911d->sd;
	lt7911d->i2c_client = client;
	lt7911d->video_irq = client->irq;
	lt7911d->fixed_1080p60 = device_property_read_bool(dev, "lontium,fixed-1080p60");
	lt7911d->mbus_fmt_code = LT7911D_MEDIA_BUS_FMT;

	err = lt7911d_probe_of(lt7911d);
	if (err) {
		v4l2_err(sd, "lt7911d_parse_of failed! err:%d\n", err);
		return err;
	}

	err = lt7911d_init_timings(lt7911d);
	if (err)
		goto err_clock;

	/* On GPIO5-windowed firmware even chip identification must wait. */
	if (!lt7911d->fixed_1080p60 && !lt7911d->gpio5) {
		msleep(100);
		err = lt7911d_sample(lt7911d, NULL, NULL, NULL);
		if (err)
			goto err_clock;
	}

	v4l2_i2c_subdev_init(sd, client, &lt7911d_ops);
	sd->flags |= V4L2_SUBDEV_FL_HAS_DEVNODE | V4L2_SUBDEV_FL_HAS_EVENTS;
	mutex_init(&lt7911d->confctl_mutex);
	err = lt7911d_init_v4l2_ctrls(lt7911d);
	if (err)
		goto err_free_hdl;

#if defined(CONFIG_MEDIA_CONTROLLER)
	lt7911d->pad.flags = MEDIA_PAD_FL_SOURCE;
	sd->entity.function = MEDIA_ENT_F_CAM_SENSOR;
	err = media_entity_pads_init(&sd->entity, 1, &lt7911d->pad);
	if (err < 0) {
		v4l2_err(sd, "media entity init failed! err:%d\n", err);
		goto err_free_hdl;
	}
#endif
	memset(facing, 0, sizeof(facing));
	if (strcmp(lt7911d->module_facing, "back") == 0)
		facing[0] = 'b';
	else
		facing[0] = 'f';

	snprintf(sd->name, sizeof(sd->name), "m%02d_%s_%s %s",
		 lt7911d->module_index, facing,
		 LT7911D_NAME, dev_name(sd->dev));
	err = v4l2_async_register_subdev_sensor_common(sd);
	if (err < 0) {
		v4l2_err(sd, "v4l2 register subdev failed! err:%d\n", err);
		goto err_clean_entity;
	}

	INIT_DELAYED_WORK(&lt7911d->delayed_work_enable_hotplug,
			lt7911d_delayed_work_enable_hotplug);
	if (lt7911d->plugin_det_gpio) {
		lt7911d->plugin_irq = gpiod_to_irq(lt7911d->plugin_det_gpio);
		if (lt7911d->plugin_irq < 0) {
			err = lt7911d->plugin_irq;
			goto err_unregister;
		}
		err = devm_request_threaded_irq(dev, lt7911d->plugin_irq, NULL,
				plugin_detect_irq_handler, IRQF_TRIGGER_FALLING |
				IRQF_TRIGGER_RISING | IRQF_ONESHOT, "lt7911d-plug",
				lt7911d);
		if (err)
			goto err_unregister;
	}

	if (lt7911d->fixed_1080p60) {
		dev_info(dev, "fixed 1080p60 receiver, no input detection or I2C access\n");
	} else if (lt7911d->video_irq) {
		err = devm_request_threaded_irq(dev, lt7911d->video_irq, NULL,
				lt7911d_res_change_irq_handler,
				IRQF_TRIGGER_RISING | IRQF_ONESHOT,
				"lt7911d", lt7911d);
		if (err)
			goto err_plugin;
	} else {
		INIT_WORK(&lt7911d->work_i2c_poll, lt7911d_work_i2c_poll);
		timer_setup(&lt7911d->timer, lt7911d_irq_poll_timer, 0);
		mod_timer(&lt7911d->timer, jiffies + msecs_to_jiffies(POLL_INTERVAL_MS));
	}

	v4l2_info(sd, "registered at 0x%02x, irq %d\n",
		  client->addr, lt7911d->video_irq);
	return 0;

err_plugin:
	if (lt7911d->plugin_det_gpio)
		devm_free_irq(dev, lt7911d->plugin_irq, lt7911d);
	cancel_delayed_work_sync(&lt7911d->delayed_work_enable_hotplug);
err_unregister:
	v4l2_async_unregister_subdev(sd);
err_clean_entity:
#if defined(CONFIG_MEDIA_CONTROLLER)
	media_entity_cleanup(&sd->entity);
#endif
err_free_hdl:
	v4l2_ctrl_handler_free(&lt7911d->hdl);
	mutex_destroy(&lt7911d->confctl_mutex);
err_clock:
	clk_disable_unprepare(lt7911d->xvclk);
	return err;
}

static int lt7911d_remove(struct i2c_client *client)
{
	struct v4l2_subdev *sd = i2c_get_clientdata(client);
	struct lt7911d_state *lt7911d = to_state(sd);

	if (lt7911d->plugin_det_gpio)
		devm_free_irq(&client->dev, lt7911d->plugin_irq, lt7911d);
	if (lt7911d->video_irq) {
		devm_free_irq(&client->dev, lt7911d->video_irq, lt7911d);
	} else if (!lt7911d->fixed_1080p60) {
		del_timer_sync(&lt7911d->timer);
		flush_work(&lt7911d->work_i2c_poll);
	}
	cancel_delayed_work_sync(&lt7911d->delayed_work_enable_hotplug);
	v4l2_async_unregister_subdev(sd);
#if defined(CONFIG_MEDIA_CONTROLLER)
	media_entity_cleanup(&sd->entity);
#endif
	v4l2_ctrl_handler_free(&lt7911d->hdl);
	mutex_destroy(&lt7911d->confctl_mutex);
	clk_disable_unprepare(lt7911d->xvclk);

	return 0;
}

#if IS_ENABLED(CONFIG_OF)
static const struct of_device_id lt7911d_of_match[] = {
	{ .compatible = "lontium,lt7911d" },
	{},
};
MODULE_DEVICE_TABLE(of, lt7911d_of_match);
#endif

static struct i2c_driver lt7911d_driver = {
	.driver = {
		.name = LT7911D_NAME,
		.of_match_table = of_match_ptr(lt7911d_of_match),
	},
	.probe = lt7911d_probe,
	.remove = lt7911d_remove,
};

static int __init lt7911d_driver_init(void)
{
	return i2c_add_driver(&lt7911d_driver);
}

static void __exit lt7911d_driver_exit(void)
{
	i2c_del_driver(&lt7911d_driver);
}

device_initcall_sync(lt7911d_driver_init);
module_exit(lt7911d_driver_exit);

MODULE_DESCRIPTION("Lontium lt7911d Type-C DP to CSI-2 bridge driver");
MODULE_AUTHOR("Jianwei Fan <jianwei.fan@rock-chips.com>");
MODULE_LICENSE("GPL v2");
