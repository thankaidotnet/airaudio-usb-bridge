/*
 * f_uac1spk.c -- USB Audio Class 1.0 stereo speaker using u_audio
 *
 * Copyright (C) 2016 Ruslan Bilovol <ruslan.bilovol@gmail.com>
 * Copyright (C) 2008 Bryan Wu <cooloney@kernel.org>
 * Copyright (C) 2008 Analog Devices, Inc
 *
 * This program is free software; you can redistribute it and/or modify
 * it under the terms of the GNU General Public License as published by
 * the Free Software Foundation; either version 2 of the License, or
 * (at your option) any later version.
 */

#include <linux/module.h>
#include <linux/usb/audio.h>

#include "u_audio.h"

#define USB_INPUT_ID		1
#define FEATURE_ID		2
#define SPEAKER_OUTPUT_ID	3
#define CHANNELS		2
#define CHANNEL_MASK		3
#define SAMPLE_BYTES		2
#define MAX_RATE		48000
#define MAX_PACKET_SIZE		((MAX_RATE / 1000 + 1) * CHANNELS * SAMPLE_BYTES)
#define FEATURE_CONTROLS	(UAC_CONTROL_BIT(UAC_FU_MUTE) | \
				 UAC_CONTROL_BIT(UAC_FU_VOLUME))
#define EP_SAMPLING_FREQ	0x01

struct speaker_opts {
	struct usb_function_instance instance;
	struct mutex lock;
	unsigned int refcnt;
	u32 c_chmask;
	u32 c_ssize;
	u32 c_srate;
	u32 req_number;
};

struct speaker_channel {
	__le16 volume;
	u8 mute;
};

struct speaker_set {
	void *value;
	u16 size;
	bool fixed_rate;
	void *saved_context;
	void (*saved_complete)(struct usb_ep *, struct usb_request *);
};

struct f_speaker {
	struct g_audio audio;
	struct speaker_channel channel[CHANNELS + 1];
	struct speaker_set set;
	u8 ac_intf;
	u8 as_intf;
	u8 as_alt;
};

static inline struct f_speaker *func_to_speaker(struct usb_function *f)
{
	return container_of(f, struct f_speaker, audio.func);
}

/* Bind patches shared descriptors before the composite core copies them. */
static DEFINE_MUTEX(bind_lock);
static bool bound;

static struct usb_interface_descriptor ac_intf = {
	.bLength = USB_DT_INTERFACE_SIZE,
	.bDescriptorType = USB_DT_INTERFACE,
	.bInterfaceClass = USB_CLASS_AUDIO,
	.bInterfaceSubClass = USB_SUBCLASS_AUDIOCONTROL,
};

DECLARE_UAC_AC_HEADER_DESCRIPTOR(1);
DECLARE_UAC_FEATURE_UNIT_DESCRIPTOR(2);

#define AC_LENGTH (UAC_DT_AC_HEADER_SIZE(1) + UAC_DT_INPUT_TERMINAL_SIZE + \
		   UAC_DT_FEATURE_UNIT_SIZE(CHANNELS) + UAC_DT_OUTPUT_TERMINAL_SIZE)

static struct uac1_ac_header_descriptor_1 ac_header = {
	.bLength = UAC_DT_AC_HEADER_SIZE(1),
	.bDescriptorType = USB_DT_CS_INTERFACE,
	.bDescriptorSubtype = UAC_HEADER,
	.bcdADC = cpu_to_le16(0x0100),
	.wTotalLength = cpu_to_le16(AC_LENGTH),
	.bInCollection = 1,
};

static struct uac_input_terminal_descriptor usb_input = {
	.bLength = UAC_DT_INPUT_TERMINAL_SIZE,
	.bDescriptorType = USB_DT_CS_INTERFACE,
	.bDescriptorSubtype = UAC_INPUT_TERMINAL,
	.bTerminalID = USB_INPUT_ID,
	.wTerminalType = cpu_to_le16(UAC_TERMINAL_STREAMING),
	.bNrChannels = CHANNELS,
	.wChannelConfig = cpu_to_le16(CHANNEL_MASK),
};

static struct uac_feature_unit_descriptor_2 feature = {
	.bLength = UAC_DT_FEATURE_UNIT_SIZE(CHANNELS),
	.bDescriptorType = USB_DT_CS_INTERFACE,
	.bDescriptorSubtype = UAC_FEATURE_UNIT,
	.bUnitID = FEATURE_ID,
	.bSourceID = USB_INPUT_ID,
	.bControlSize = 2,
	.bmaControls = {
		cpu_to_le16(FEATURE_CONTROLS),
		cpu_to_le16(FEATURE_CONTROLS),
		cpu_to_le16(FEATURE_CONTROLS),
	},
};

static struct uac1_output_terminal_descriptor speaker_output = {
	.bLength = UAC_DT_OUTPUT_TERMINAL_SIZE,
	.bDescriptorType = USB_DT_CS_INTERFACE,
	.bDescriptorSubtype = UAC_OUTPUT_TERMINAL,
	.bTerminalID = SPEAKER_OUTPUT_ID,
	.wTerminalType = cpu_to_le16(UAC_OUTPUT_TERMINAL_SPEAKER),
	.bSourceID = FEATURE_ID,
};

static struct usb_interface_descriptor as_idle = {
	.bLength = USB_DT_INTERFACE_SIZE,
	.bDescriptorType = USB_DT_INTERFACE,
	.bInterfaceClass = USB_CLASS_AUDIO,
	.bInterfaceSubClass = USB_SUBCLASS_AUDIOSTREAMING,
};

static struct usb_interface_descriptor as_active = {
	.bLength = USB_DT_INTERFACE_SIZE,
	.bDescriptorType = USB_DT_INTERFACE,
	.bAlternateSetting = 1,
	.bNumEndpoints = 1,
	.bInterfaceClass = USB_CLASS_AUDIO,
	.bInterfaceSubClass = USB_SUBCLASS_AUDIOSTREAMING,
};

static struct uac1_as_header_descriptor as_header = {
	.bLength = UAC_DT_AS_HEADER_SIZE,
	.bDescriptorType = USB_DT_CS_INTERFACE,
	.bDescriptorSubtype = UAC_AS_GENERAL,
	.bTerminalLink = USB_INPUT_ID,
	.bDelay = 1,
	.wFormatTag = cpu_to_le16(UAC_FORMAT_TYPE_I_PCM),
};

DECLARE_UAC_FORMAT_TYPE_I_DISCRETE_DESC(1);

static struct uac_format_type_i_discrete_descriptor_1 format = {
	.bLength = UAC_FORMAT_TYPE_I_DISCRETE_DESC_SIZE(1),
	.bDescriptorType = USB_DT_CS_INTERFACE,
	.bDescriptorSubtype = UAC_FORMAT_TYPE,
	.bFormatType = UAC_FORMAT_TYPE_I,
	.bNrChannels = CHANNELS,
	.bSubframeSize = SAMPLE_BYTES,
	.bBitResolution = SAMPLE_BYTES * 8,
	.bSamFreqType = 1,
};

static struct usb_endpoint_descriptor fs_ep = {
	.bLength = USB_DT_ENDPOINT_AUDIO_SIZE,
	.bDescriptorType = USB_DT_ENDPOINT,
	.bEndpointAddress = USB_DIR_OUT,
	.bmAttributes = USB_ENDPOINT_XFER_ISOC | USB_ENDPOINT_SYNC_ADAPTIVE,
	.wMaxPacketSize = cpu_to_le16(MAX_PACKET_SIZE),
	.bInterval = 1,
};

static struct usb_endpoint_descriptor hs_ep;

static struct uac_iso_endpoint_descriptor class_ep = {
	.bLength = UAC_ISO_ENDPOINT_DESC_SIZE,
	.bDescriptorType = USB_DT_CS_ENDPOINT,
	.bDescriptorSubtype = UAC_EP_GENERAL,
	.bmAttributes = UAC_EP_CS_ATTR_SAMPLE_RATE,
};

#define SPEAKER_DESCRIPTORS(ep)					\
	(struct usb_descriptor_header *)&ac_intf,		\
	(struct usb_descriptor_header *)&ac_header,		\
	(struct usb_descriptor_header *)&usb_input,		\
	(struct usb_descriptor_header *)&feature,		\
	(struct usb_descriptor_header *)&speaker_output,		\
	(struct usb_descriptor_header *)&as_idle,		\
	(struct usb_descriptor_header *)&as_active,		\
	(struct usb_descriptor_header *)&as_header,		\
	(struct usb_descriptor_header *)&format,			\
	(struct usb_descriptor_header *)&ep,			\
	(struct usb_descriptor_header *)&class_ep,		\
	NULL

static struct usb_descriptor_header *fs_desc[] = { SPEAKER_DESCRIPTORS(fs_ep) };
static struct usb_descriptor_header *hs_desc[] = { SPEAKER_DESCRIPTORS(hs_ep) };

static struct usb_string strings[] = {
	{ .s = "Speaker" },
	{ }
};

static struct usb_gadget_strings english = {
	.language = 0x0409,
	.strings = strings,
};

static struct usb_gadget_strings *speaker_strings[] = { &english, NULL };

static void restore_ep0(struct usb_request *req, struct speaker_set *set)
{
	req->context = set->saved_context;
	req->complete = set->saved_complete;
}

static void speaker_set_complete(struct usb_ep *ep, struct usb_request *req)
{
	struct speaker_set *set = req->context;

	restore_ep0(req, set);
	if (req->status)
		return;
	if (req->actual != set->size ||
	    (set->fixed_rate && memcmp(req->buf, set->value, set->size)))
		usb_ep_set_halt(ep);
	else if (!set->fixed_rate)
		memcpy(set->value, req->buf, set->size);
}

static int speaker_setup(struct usb_function *f, const struct usb_ctrlrequest *ctrl)
{
	struct f_speaker *spk = func_to_speaker(f);
	struct usb_composite_dev *cdev = f->config->cdev;
	struct usb_request *req = cdev->req;
	u16 index = le16_to_cpu(ctrl->wIndex);
	u16 value = le16_to_cpu(ctrl->wValue);
	u16 length = le16_to_cpu(ctrl->wLength);
	u8 selector = value >> 8;
	u8 channel = value & 0xff;
	u8 recipient = ctrl->bRequestType & ~USB_DIR_IN;
	__le16 limit;
	void *payload;
	u16 size;
	int ret;

	switch (recipient) {
	case USB_TYPE_CLASS | USB_RECIP_INTERFACE:
		if (index != ((FEATURE_ID << 8) | spk->ac_intf) ||
		    channel > CHANNELS)
			return -EOPNOTSUPP;
		if (selector == UAC_FU_MUTE) {
			payload = &spk->channel[channel].mute;
			size = sizeof(spk->channel[channel].mute);
		} else if (selector == UAC_FU_VOLUME) {
			payload = &spk->channel[channel].volume;
			size = sizeof(spk->channel[channel].volume);
		} else {
			return -EOPNOTSUPP;
		}
		break;
	case USB_TYPE_CLASS | USB_RECIP_ENDPOINT:
		if (index != fs_ep.bEndpointAddress ||
		    value != (EP_SAMPLING_FREQ << 8))
			return -EOPNOTSUPP;
		payload = format.tSamFreq[0];
		size = sizeof(format.tSamFreq[0]);
		break;
	default:
		return -EOPNOTSUPP;
	}

	if (ctrl->bRequestType & USB_DIR_IN) {
		switch (ctrl->bRequest) {
		case UAC_GET_CUR:
			break;
		case UAC_GET_MIN:
		case UAC_GET_MAX:
		case UAC_GET_RES:
			if (recipient == (USB_TYPE_CLASS | USB_RECIP_ENDPOINT))
				return -EOPNOTSUPP;
			/* HearBridge returns the current mute byte for all four reads. */
			if (selector == UAC_FU_VOLUME) {
				if (ctrl->bRequest == UAC_GET_MIN)
					limit = cpu_to_le16(-90 * 256);
				else if (ctrl->bRequest == UAC_GET_RES)
					limit = cpu_to_le16(256);
				else
					limit = 0;
				payload = &limit;
			}
			break;
		default:
			return -EOPNOTSUPP;
		}
		if (!length)
			return -EOPNOTSUPP;
		req->length = min_t(u16, length, size);
		memcpy(req->buf, payload, req->length);
		req->zero = req->length < length;
		return usb_ep_queue(cdev->gadget->ep0, req, GFP_ATOMIC);
	}

	if (ctrl->bRequest != UAC_SET_CUR || length != size)
		return -EOPNOTSUPP;
	spk->set.value = payload;
	spk->set.size = size;
	spk->set.fixed_rate = recipient == (USB_TYPE_CLASS | USB_RECIP_ENDPOINT);
	/* Android can reuse the composite request before composite_setup runs. */
	spk->set.saved_context = req->context;
	spk->set.saved_complete = req->complete;
	req->context = &spk->set;
	req->complete = speaker_set_complete;
	req->length = size;
	req->zero = 0;
	ret = usb_ep_queue(cdev->gadget->ep0, req, GFP_ATOMIC);
	if (ret)
		restore_ep0(req, &spk->set);
	return ret;
}

static void speaker_disable(struct usb_function *f)
{
	struct f_speaker *spk = func_to_speaker(f);

	if (spk->as_alt) {
		u_audio_stop_capture(&spk->audio);
		spk->as_alt = 0;
	}
}

static int speaker_set_alt(struct usb_function *f, unsigned intf, unsigned alt)
{
	struct f_speaker *spk = func_to_speaker(f);
	int ret;

	if (intf == spk->ac_intf)
		return alt ? -EINVAL : 0;
	if (intf != spk->as_intf || alt > 1)
		return -EINVAL;

	/* SET_INTERFACE also resets a currently selected alternate setting. */
	speaker_disable(f);
	if (!alt)
		return 0;

	ret = u_audio_start_capture(&spk->audio);
	if (ret) {
		/* The core can run out of requests after it enables the endpoint. */
		u_audio_stop_capture(&spk->audio);
		return ret;
	}
	spk->as_alt = 1;
	return 0;
}

static int speaker_get_alt(struct usb_function *f, unsigned intf)
{
	struct f_speaker *spk = func_to_speaker(f);

	if (intf == spk->ac_intf)
		return 0;
	if (intf == spk->as_intf)
		return spk->as_alt;
	return -EINVAL;
}

static int speaker_bind(struct usb_configuration *c, struct usb_function *f)
{
	struct f_speaker *spk = func_to_speaker(f);
	struct g_audio *audio = &spk->audio;
	struct speaker_opts *opts = container_of(f->fi, struct speaker_opts, instance);
	struct usb_composite_dev *cdev = c->cdev;
	struct usb_string *us;
	int ret;

	if (opts->c_chmask != CHANNEL_MASK || opts->c_ssize != SAMPLE_BYTES ||
	    !opts->c_srate || opts->c_srate > MAX_RATE ||
	    !opts->req_number || opts->req_number > UINT_MAX / MAX_PACKET_SIZE)
		return -EINVAL;

	mutex_lock(&bind_lock);
	if (bound) {
		ret = -EBUSY;
		goto unlock;
	}

	us = usb_gstrings_attach(cdev, speaker_strings, ARRAY_SIZE(strings) - 1);
	if (IS_ERR(us)) {
		ret = PTR_ERR(us);
		goto unlock;
	}
	ac_intf.iInterface = us[0].id;

	ret = usb_interface_id(c, f);
	if (ret < 0)
		goto unlock;
	ac_intf.bInterfaceNumber = ret;
	spk->ac_intf = ret;

	ret = usb_interface_id(c, f);
	if (ret < 0)
		goto unlock;
	ac_header.baInterfaceNr[0] = ret;
	as_idle.bInterfaceNumber = ret;
	as_active.bInterfaceNumber = ret;
	spk->as_intf = ret;

	format.tSamFreq[0][0] = opts->c_srate;
	format.tSamFreq[0][1] = opts->c_srate >> 8;
	format.tSamFreq[0][2] = opts->c_srate >> 16;
	fs_ep.bEndpointAddress = USB_DIR_OUT;
	audio->out_ep = usb_ep_autoconfig(cdev->gadget, &fs_ep);
	if (!audio->out_ep) {
		ret = -ENODEV;
		goto unlock;
	}
	hs_ep = fs_ep;
	hs_ep.bInterval = 4;

	ret = usb_assign_descriptors(f, fs_desc, hs_desc, NULL, NULL);
	if (ret)
		goto release_ep;

	audio->gadget = cdev->gadget;
	audio->out_ep_maxpsize = le16_to_cpu(fs_ep.wMaxPacketSize);
	audio->params.c_chmask = opts->c_chmask;
	audio->params.c_ssize = opts->c_ssize;
	audio->params.c_srate = opts->c_srate;
	audio->params.p_chmask = 0;
	audio->params.req_number = opts->req_number;
	ret = g_audio_setup(audio, "UAC1_PCM", "UAC1_Gadget");
	if (ret) {
		/* The core frees the chip on setup failure. */
		audio->uac = NULL;
		audio->gadget = NULL;
		usb_free_all_descriptors(f);
		goto release_ep;
	}
	bound = true;
	goto unlock;

release_ep:
	usb_ep_autoconfig_release(audio->out_ep);
	audio->out_ep = NULL;
unlock:
	mutex_unlock(&bind_lock);
	return ret;
}

static void speaker_unbind(struct usb_configuration *c, struct usb_function *f)
{
	struct g_audio *audio = func_to_g_audio(f);

	speaker_disable(f);
	g_audio_cleanup(audio);
	audio->uac = NULL;
	audio->gadget = NULL;
	usb_ep_autoconfig_release(audio->out_ep);
	audio->out_ep = NULL;
	usb_free_all_descriptors(f);
	mutex_lock(&bind_lock);
	bound = false;
	mutex_unlock(&bind_lock);
}

static inline struct speaker_opts *item_to_opts(struct config_item *item)
{
	return container_of(to_config_group(item), struct speaker_opts, instance.group);
}

static void speaker_attr_release(struct config_item *item)
{
	usb_put_function_instance(&item_to_opts(item)->instance);
}

static struct configfs_item_operations speaker_item_ops = {
	.release = speaker_attr_release,
};

#define SPEAKER_ATTRIBUTE(name)							\
static ssize_t speaker_##name##_show(struct config_item *item, char *page)	\
{										\
	struct speaker_opts *opts = item_to_opts(item);				\
	ssize_t ret;								\
										\
	mutex_lock(&opts->lock);						\
	ret = sprintf(page, "%u\n", opts->name);				\
	mutex_unlock(&opts->lock);						\
	return ret;								\
}										\
										\
static ssize_t speaker_##name##_store(struct config_item *item,			\
				      const char *page, size_t len)		\
{										\
	struct speaker_opts *opts = item_to_opts(item);				\
	int ret;								\
										\
	mutex_lock(&opts->lock);						\
	if (opts->refcnt)							\
		ret = -EBUSY;							\
	else									\
		ret = kstrtou32(page, 0, &opts->name);				\
	mutex_unlock(&opts->lock);						\
	return ret ? ret : (ssize_t)len;					\
}										\
CONFIGFS_ATTR(speaker_, name)

SPEAKER_ATTRIBUTE(c_chmask);
SPEAKER_ATTRIBUTE(c_srate);
SPEAKER_ATTRIBUTE(c_ssize);
SPEAKER_ATTRIBUTE(req_number);

static struct configfs_attribute *speaker_attrs[] = {
	&speaker_attr_c_chmask,
	&speaker_attr_c_srate,
	&speaker_attr_c_ssize,
	&speaker_attr_req_number,
	NULL,
};

static struct config_item_type speaker_type = {
	.ct_item_ops = &speaker_item_ops,
	.ct_attrs = speaker_attrs,
	.ct_owner = THIS_MODULE,
};

static void speaker_free_inst(struct usb_function_instance *fi)
{
	kfree(container_of(fi, struct speaker_opts, instance));
}

static struct usb_function_instance *speaker_alloc_inst(void)
{
	struct speaker_opts *opts;

	opts = kzalloc(sizeof(*opts), GFP_KERNEL);
	if (!opts)
		return ERR_PTR(-ENOMEM);
	mutex_init(&opts->lock);
	opts->instance.free_func_inst = speaker_free_inst;
	config_group_init_type_name(&opts->instance.group, "", &speaker_type);
	opts->c_chmask = CHANNEL_MASK;
	opts->c_ssize = SAMPLE_BYTES;
	opts->c_srate = MAX_RATE;
	/*
	 * Late dwc3 interrupts with two queued requests lost whole 1 ms packets
	 * in one or two 3-4 ms gaps per 30 s. Sixteen had no loss in two minutes.
	 */
	opts->req_number = 16;
	return &opts->instance;
}

static void speaker_free(struct usb_function *f)
{
	struct speaker_opts *opts = container_of(f->fi, struct speaker_opts, instance);

	mutex_lock(&opts->lock);
	opts->refcnt--;
	mutex_unlock(&opts->lock);
	kfree(func_to_speaker(f));
}

static struct usb_function *speaker_alloc(struct usb_function_instance *fi)
{
	struct speaker_opts *opts = container_of(fi, struct speaker_opts, instance);
	struct f_speaker *spk;
	struct usb_function *f;

	spk = kzalloc(sizeof(*spk), GFP_KERNEL);
	if (!spk)
		return ERR_PTR(-ENOMEM);
	mutex_lock(&opts->lock);
	opts->refcnt++;
	mutex_unlock(&opts->lock);

	f = &spk->audio.func;
	f->name = "uac1spk";
	f->bind = speaker_bind;
	f->unbind = speaker_unbind;
	f->set_alt = speaker_set_alt;
	f->get_alt = speaker_get_alt;
	f->setup = speaker_setup;
	f->disable = speaker_disable;
	f->free_func = speaker_free;
	return f;
}

DECLARE_USB_FUNCTION_INIT(uac1spk, speaker_alloc_inst, speaker_alloc);
MODULE_LICENSE("GPL");
MODULE_AUTHOR("Ruslan Bilovol");
MODULE_DESCRIPTION("USB Audio Class 1.0 stereo speaker gadget function");
