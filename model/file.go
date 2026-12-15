/*
 * @Author: LinkLeong link@icewhale.com
 * @Date: 2022-05-20 16:27:12
 * @LastEditors: LinkLeong
 * @LastEditTime: 2022-06-09 18:18:46
 * @FilePath: /CasaOS/model/file.go
 * @Description:
 * @Website: https://www.casaos.io
 * Copyright (c) 2022 by icewhale, All Rights Reserved.
 */
package model

type FileOperate struct {
	Type          string     `json:"type" binding:"required"`
	Item          []FileItem `json:"item" binding:"required"`
	TotalSize     int64      `json:"total_size"`
	ProcessedSize int64      `json:"processed_size"`
	To            string     `json:"to" binding:"required"`
	Style         string     `json:"style"`
	Finished      bool       `json:"finished"`
	Error         string     `json:"-"` // the first failure of the task, for the notifier
	Skipped       int        `json:"-"` // entries an extraction left out: links, devices, names leading out
	Format        string     `json:"-"` // the format of an archive made: zip, tar or tar.gz
	Name          string     `json:"-"` // its name, without the extension
	// Account is the account of role user that asked, "" for the owner: its folders are
	// read again when the task runs, and the task runs inside them (CasaOS#168).
	Account string `json:"-"`
	// Selected is the count of items of a task whose items were dropped unrun, for its event.
	Selected int `json:"-"`
}

type FileItem struct {
	From          string `json:"from" binding:"required"`
	Finished      bool   `json:"finished"`
	Size          int64  `json:"size"`
	ProcessedSize int64  `json:"processed_size"`
}

type FileUpdate struct {
	FilePath    string `json:"path" binding:"required"`
	FileContent string `json:"content" binding:"required"`
}
