/*
 * @Author: LinkLeong link@icewhale.com
 * @Date: 2022-05-13 18:15:46
 * @LastEditors: LinkLeong
 * @LastEditTime: 2022-09-02 22:12:34
 * @FilePath: /CasaOS/model/sys_common.go
 * @Description:
 * @Website: https://www.casaos.io
 * Copyright (c) 2022 by icewhale, All Rights Reserved.
 */
package model

// 系统配置
type SysInfoModel struct {
	Name string // 系统名称
}

// 服务配置
type ServerModel struct {
	HttpPort         string
	RunMode          string
	LockAccount      bool
	Token            string
	SambaMainConfig  string // "managed" (default): CasaOS writes /etc/samba/smb.conf; "external": the host owns it (must include smb.casa.conf), CasaOS writes only smb.casa.conf
	USBAutoMount     string
	UpdateUrl        string
	UpdateVersionUrl string
	// ImageManaged: the system image owns updates, packages, the OS upgrade and
	// modules (e.g. NixOS, A/B images); modules come from the image provider,
	// the rest is not offered
	ImageManaged bool
	// ModuleCatalogue: the catalogue the image provider reads (modules of the
	// image, source "image"); empty: /usr/share/casaos/modules/catalogue.json
	ModuleCatalogue string
}

// 服务配置
type APPModel struct {
	LogPath        string
	LogSaveName    string
	LogFileExt     string
	DateStrFormat  string
	DateTimeFormat string
	UserDataPath   string
	TimeFormat     string
	DateFormat     string
	DBPath         string
	ShellPath      string
}
type CommonModel struct {
	RuntimePath string
}

// 公共返回模型
type Result struct {
	Success int         `json:"success" example:"200"`
	Message string      `json:"message" example:"ok"`
	Data    interface{} `json:"data" example:"返回结果"`
}

type FileSetting struct {
	ShareDir    []string `json:"share_dir" delim:"|"`
	DownloadDir string   `json:"download_dir"`
	// ManagementRoots: comma-separated directories the file API may touch
	// (pkg/fileroots); empty: anywhere (unchanged)
	ManagementRoots string
	// TrustedLinks: comma-separated symlinks the owner's file writes follow
	// (fileroots.OpenWrite), each directly in / or /DATA and owned by root
	TrustedLinks string
}

// ModulesSetting is the [modules] section. OnlineCatalogue false: the box neither fetches the
// online catalogue of the modules nor reads the one it already has.
type ModulesSetting struct {
	OnlineCatalogue bool
}

type BaseInfo struct {
	Hash       string `json:"i"`
	Version    string `json:"v"`
	Channel    string `json:"c,omitempty"`
	DriveModel string `json:"m,omitempty"`
}
