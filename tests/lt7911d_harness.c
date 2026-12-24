// SPDX-License-Identifier: GPL-2.0
/* Exercise the driver's register transactions with the host V4L2 ABI. */
#include <assert.h>
#include <errno.h>
#include <linux/videodev2.h>
#include <linux/v4l2-dv-timings.h>
#include <stdbool.h>
#include <stdint.h>
#include <string.h>

typedef uint8_t u8;
typedef uint16_t u16;
typedef uint32_t u32;
typedef uint64_t u64;
#define BIT(n) (1U << (n))
#include "lt7911d.h"

struct i2c_client {
	u8 bank, regs[65536];
	int writes, release_errors, short_reg, read_error, lose_lock;
};

struct lt7911d_state {
	struct i2c_client *i2c_client;
	int *gpio5, *plugin_det_gpio;
	int video_irq;
	bool fixed_1080p60;
	u8 csi_lanes_in_use;
	int64_t link_hz;
	int signal_error;
	struct v4l2_dv_timings timings;
};

struct v4l2_subdev {
	struct lt7911d_state *state;
};

#define to_state(sd) ((sd)->state)
#define mutex_lock(lock) ((void)0)
#define mutex_unlock(lock) ((void)0)

static int level, drop_during_delay;

static int gpiod_get_value_cansleep(int *gpio)
{
	return *gpio;
}

static void usleep_range(int min, int max)
{
	assert(min >= 10000 && max < 20000);
	if (drop_during_delay)
		level = 0;
}

static u16 get_unaligned_be16(const u8 *data)
{
	return (data[0] << 8) | data[1];
}

static int i2c_smbus_write_byte_data(struct i2c_client *c, u8 offset, u8 value)
{
	int reg = (c->bank << 8) | offset;

	c->writes++;
	if (offset == 0xff) {
		c->bank = value;
		return 0;
	}
	assert(level || (reg == 0x80ee && !value));
	if (reg == 0x80ee && !value && c->release_errors) {
		c->release_errors--;
		return -EREMOTEIO;
	}
	if (reg == 0xa034) {
		assert(value == 0x21 || value == 0x1a);
		unsigned int khz = value == 0x21 ? 74250 : 100000;
		c->regs[0xb8b1] = 0xf0 | (khz >> 16);
		c->regs[0xb8b2] = khz >> 8;
		c->regs[0xb8b3] = khz;
	}
	c->regs[reg] = value;
	return 0;
}

static int i2c_smbus_read_i2c_block_data(struct i2c_client *c, u8 offset,
					 u8 length, u8 *data)
{
	int reg = (c->bank << 8) | offset;

	assert(level && c->regs[0x80ee] == 1 && length <= 32);
	if (c->read_error)
		return c->read_error;
	memcpy(data, &c->regs[reg], length);
	if (c->lose_lock && reg == 0xd286)
		c->regs[0xb8b0] = 0x40;
	return length - (c->short_reg == reg);
}

#include "driver-sample.inc"

static void check_cache(struct lt7911d_state *state)
{
	struct v4l2_subdev sd = { .state = state };
	struct v4l2_dv_timings result;
	int writes = state->i2c_client->writes;

	assert(!level);
	assert(lt7911d_s_stream(&sd, 1) == -ENOLCK);
	state->signal_error = 0;
	state->timings.bt.width = 1920;
	state->timings.bt.pixelclock = 148500000;
	assert(!lt7911d_g_dv_timings(&sd, &result));
	assert(result.bt.width == 1920);
	assert(!lt7911d_s_stream(&sd, 1));
	state->signal_error = -ENOLCK;
	assert(lt7911d_g_dv_timings(&sd, &result) == -ENOLCK);
	assert(!result.bt.width && !result.bt.pixelclock);
	assert(lt7911d_s_stream(&sd, 1) == -ENOLCK);
	assert(!lt7911d_s_stream(&sd, 0));
	assert(state->i2c_client->writes == writes);
}

static int sample(struct lt7911d_state *s)
{
	u32 link = 0, audio = 0;
	struct v4l2_dv_timings t = {};
	int ret = lt7911d_sample(s, &t, &link, &audio);

	if (!ret) {
		assert(t.bt.width == 1920 && t.bt.height == 1080);
		assert(t.bt.hsync == 44 && t.bt.vsync == 5);
		assert(t.bt.hbackporch == 148 && t.bt.vfrontporch == 4);
		assert(t.bt.pixelclock == 148500000);
		assert(link == 400000000 && audio == 48000);
	}
	return ret;
}

static void check_fixed(void)
{
	struct i2c_client client = {};
	struct lt7911d_state state = {
		.i2c_client = &client, .fixed_1080p60 = true, .csi_lanes_in_use = 4,
	};
	struct v4l2_subdev sd = { .state = &state };
	struct v4l2_dv_timings t;

	assert(!lt7911d_init_timings(&state));
	assert(state.link_hz == 330000000);
	assert(sample(&state) == -EOPNOTSUPP);
	assert(!lt7911d_g_dv_timings(&sd, &t));
	assert(t.bt.width == 1920 && t.bt.height == 1080 && !t.bt.interlaced);
	assert(V4L2_DV_BT_FRAME_WIDTH(&t.bt) == 2200);
	assert(V4L2_DV_BT_FRAME_HEIGHT(&t.bt) == 1125);
	assert(t.bt.pixelclock == 148500000);
	assert(!lt7911d_s_stream(&sd, 1));
	assert(!lt7911d_s_stream(&sd, 0));
	assert(!client.writes);

	state.gpio5 = &level;
	assert(lt7911d_init_timings(&state) == -EINVAL);
	state.gpio5 = NULL;
	state.video_irq = 1;
	assert(lt7911d_init_timings(&state) == -EINVAL);
	state.video_irq = 0;
	state.plugin_det_gpio = &level;
	assert(lt7911d_init_timings(&state) == -EINVAL);
	state.plugin_det_gpio = NULL;
	state.csi_lanes_in_use = 2;
	assert(lt7911d_init_timings(&state) == -EINVAL);
}

int main(void)
{
	struct i2c_client client = {};
	struct lt7911d_state state = { .i2c_client = &client, .gpio5 = &level };
	u8 *r = client.regs;

	check_fixed();
	assert(!lt7911d_init_timings(&state));
	assert(state.signal_error == -ENOLCK && state.link_hz == 400000000);
	assert(sample(&state) == -EAGAIN && !client.writes);
	level = 1;
	assert(sample(&state) == -ENODEV && !r[0x80ee]);
	r[0xa000] = 0x16;
	r[0xa001] = 0x05;
	assert(sample(&state) == -ENOLCK && !r[0x80ee]);
	r[0xd217] = 0x40;
	r[0xb8b0] = 0x50;
	r[0xd155] = 48;
	r[0xd158] = 0x80;
	const u8 counters[] = {
		5, 36, 4, 0x04, 0x4c, 0x03, 0xc0,
		[0x94 - 0x86] = 0, 22, 0x04, 0x38, 0, 74,
		[0x9c - 0x86] = 0, 44, 0x04, 0x65
	};
	memcpy(&r[0xd286], counters, sizeof(counters));
	assert(!sample(&state) && !r[0x80ee]);
	r[0xd217] |= 1;
	assert(sample(&state) == -ENOLCK && !r[0x80ee]);
	r[0xd217] = 0x40;
	r[0xd28a]++;
	assert(sample(&state) == -ENOLCK && !r[0x80ee]);
	r[0xd28a]--;
	client.short_reg = 0xd286;
	assert(sample(&state) == -EIO && !r[0x80ee]);
	client.short_reg = 0;
	client.read_error = -ETIMEDOUT;
	assert(sample(&state) == -ETIMEDOUT && !r[0x80ee]);
	client.read_error = 0;
	client.lose_lock = 1;
	assert(sample(&state) == -ENOLCK && !r[0x80ee]);
	client.lose_lock = 0;
	r[0xb8b0] = 0x50;
	client.release_errors = 1;
	assert(!sample(&state) && !r[0x80ee]);
	drop_during_delay = 1;
	assert(sample(&state) == -EAGAIN && !r[0x80ee]);
	check_cache(&state);
	return 0;
}
